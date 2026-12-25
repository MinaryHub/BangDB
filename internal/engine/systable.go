package engine

import (
	"fmt"
	"sort"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
)

// Tables that describe the database, computed when they are read:
//
//	sqlite_schema, sqlite_master   type, name, tbl_name, rootpage and sql of
//	                               every table, index, view and trigger
//	sqlite_temp_schema,            the same for the TEMP objects of the
//	sqlite_temp_master             session
//	sqlite_sequence                name and seq (the largest rowid used so
//	                               far) of the AUTOINCREMENT tables
//	pragma_NAME [(argument)]       the rows of PRAGMA NAME, for the pragmas
//	                               that only read

func schemaTable(temp bool) *tableFunc {
	return &tableFunc{name: "sqlite_schema", cols: []string{"type", "name", "tbl_name", "rootpage", "sql"},
		xrows: func(x *execCtx, _ []any, emit func([]any) (bool, error)) error {
			for _, o := range x.schemaObjects(x.withTemp().part(temp), true) {
				row := []any{o.typ, o.name, o.table, o.root, nil}
				if o.sql != "" {
					row[4] = strings.TrimSuffix(o.sql, ";")
				}
				if cont, err := emit(row); !cont || err != nil {
					return err
				}
			}
			return nil
		}}
}

func sequenceTable(temp bool) *tableFunc {
	return &tableFunc{name: "sqlite_sequence", cols: []string{"name", "seq"},
		xrows: func(x *execCtx, _ []any, emit func([]any) (bool, error)) error { return x.sequences(temp, emit) }}
}

func (x *execCtx) sequences(temp bool, emit func([]any) (bool, error)) error {
	for _, t := range x.cat.part(temp).sortedTables() {
		if !t.autoIncrement() {
			continue
		}
		seq, err := x.sequence(t)
		if err != nil {
			return err
		}
		if seq == 0 {
			continue // nothing was inserted yet
		}
		if cont, err := emit([]any{t.Name, seq}); !cont || err != nil {
			return err
		}
	}
	return nil
}

// systemTable returns the system table called name, or nil.
func (x *execCtx) systemTable(sch, name string) *tableFunc {
	name = strings.ToLower(name)
	switch name {
	case "sqlite_schema", "sqlite_master":
		return schemaTable(sch == "temp")
	case "sqlite_temp_schema", "sqlite_temp_master":
		return schemaTable(true)
	case "sqlite_sequence":
		return sequenceTable(sch == "temp")
	}
	if fn := pragmaFunc(name); fn != nil && fn.minArgs == 0 {
		return fn
	}
	return nil
}

// tableFunc finds the table-valued function called with nargs arguments.
func (x *execCtx) tableFunc(name string, nargs int) (*tableFunc, error) {
	if fn := pragmaFunc(strings.ToLower(name)); fn != nil {
		if nargs < fn.minArgs || nargs > fn.maxArgs {
			return nil, fmt.Errorf("bangdb: wrong number of arguments to %s()", fn.name)
		}
		return fn, nil
	}
	return lookupTableFunc(name, nargs)
}

// pragmaColumns are the result columns of the pragmas that can be read as
// tables; the ones in pragmaArg need an argument.
var pragmaColumns = map[string][]string{
	"collation_list":    {"seq", "name"},
	"database_list":     {"seq", "name", "file"},
	"foreign_key_check": {"table", "rowid", "parent", "fkid"},
	"foreign_key_list":  {"id", "seq", "table", "from", "to", "on_update", "on_delete", "match"},
	"function_list":     {"name", "type", "narg"},
	"index_info":        {"seqno", "cid", "name"},
	"index_list":        {"seq", "name", "unique", "origin", "partial"},
	"index_xinfo":       {"seqno", "cid", "name", "desc", "coll", "key"},
	"integrity_check":   {"integrity_check"},
	"page_count":        {"page_count"},
	"page_size":         {"page_size"},
	"pragma_list":       {"name"},
	"schema":            {"type", "name", "tbl_name", "sql"},
	"table_info":        {"cid", "name", "type", "notnull", "dflt_value", "pk"},
	"table_list":        {"name", "type", "kind", "ncol"},
	"table_xinfo":       {"cid", "name", "type", "notnull", "dflt_value", "pk", "hidden"},
	"user_version":      {"user_version"},
}

var pragmaArg = map[string]bool{"foreign_key_list": true, "index_info": true, "index_list": true, "index_xinfo": true,
	"table_info": true, "table_xinfo": true}

func pragmaFunc(name string) *tableFunc {
	pragma, ok := strings.CutPrefix(name, "pragma_")
	if !ok || pragmaColumns[pragma] == nil {
		return nil
	}
	fn := &tableFunc{name: name, cols: pragmaColumns[pragma], maxArgs: 2}
	if pragmaArg[pragma] {
		fn.minArgs = 1
	}
	fn.xrows = func(x *execCtx, args []any, emit func([]any) (bool, error)) error {
		st := &sql.Pragma{Name: pragma, Call: true}
		if len(args) > 1 && args[1] != nil { // the schema
			name, _ := args[1].(string)
			if st.Schema = strings.ToLower(name); st.Schema != "main" && st.Schema != "temp" {
				return fmt.Errorf("bangdb: unknown database %v", args[1])
			}
		}
		if len(args) > 0 {
			if args[0] == nil {
				return nil
			}
			st.Value = &sql.Literal{Value: args[0]}
			if strings.HasPrefix(pragma, "table_") || pragma == "index_list" || pragma == "foreign_key_list" {
				// In a join over sqlite_schema, names without rows are
				// just skipped.
				if n, ok := args[0].(string); ok && x.cat.findTable(st.Schema, n) == nil && x.cat.findView(st.Schema, n) == nil {
					return nil
				}
			}
		}
		res, err := x.pragma(st)
		if err != nil {
			return err
		}
		for _, row := range res.Rows {
			if cont, err := emit(row); !cont || err != nil {
				return err
			}
		}
		return nil
	}
	return fn
}

type schemaObject struct {
	typ, name, table, sql string
	root                  int64
}

// schemaObjects lists the tables, indexes, views and triggers with their
// CREATE statements; auto includes the indexes of constraints, which have
// none.
func (x *execCtx) schemaObjects(in *schema, auto bool) []schemaObject {
	var out []schemaObject
	for _, t := range in.sortedTables() {
		n := t.Name
		cl := in.closure(n)
		o := schemaObject{"table", t.Name, t.Name, t.createSQL(), int64(t.Root)}
		if cl != nil {
			o.typ, o.table, o.sql = "closure", cl.Source, in.DescribeClosure(n)
		}
		out = append(out, o)
		ixs := append([]*Index(nil), t.indexes...)
		sort.Slice(ixs, func(i, j int) bool { return ixs[i].Name < ixs[j].Name })
		for _, ix := range ixs {
			o := schemaObject{"index", ix.Name, t.Name, ix.createSQL(), int64(ix.Root)}
			if ix.Auto || cl != nil && strings.EqualFold(ix.Name, cl.DesIndex) {
				if o.sql = ""; !auto {
					continue
				}
			}
			out = append(out, o)
		}
	}
	for _, v := range in.sortedViews() {
		out = append(out, schemaObject{"view", v.Name, v.Name, in.DescribeView(v.Name), 0})
	}
	for _, tr := range in.sortedTriggers() {
		out = append(out, schemaObject{"trigger", tr.Name, tr.Table, in.DescribeTrigger(tr.Name), 0})
	}
	return out
}
