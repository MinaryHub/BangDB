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
//	sqlite_sequence                name and seq (the largest rowid used so
//	                               far) of the AUTOINCREMENT tables
//	pragma_NAME [(argument)]       the rows of PRAGMA NAME, for the pragmas
//	                               that only read

var schemaTable = &tableFunc{name: "sqlite_schema", cols: []string{"type", "name", "tbl_name", "rootpage", "sql"},
	xrows: func(x *execCtx, _ []any, emit func([]any) (bool, error)) error {
		for _, o := range x.schemaObjects(true) {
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

var sequenceTable = &tableFunc{name: "sqlite_sequence", cols: []string{"name", "seq"},
	xrows: func(x *execCtx, _ []any, emit func([]any) (bool, error)) error {
		tables := x.cat.TableNames()
		sort.Strings(tables)
		for _, name := range tables {
			t := x.cat.table(name)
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
	}}

// systemTable returns the system table called name, or nil.
func (x *execCtx) systemTable(name string) *tableFunc {
	name = strings.ToLower(name)
	if name == "sqlite_schema" || name == "sqlite_master" {
		return schemaTable
	}
	if name == "sqlite_sequence" {
		return sequenceTable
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
	fn := &tableFunc{name: name, cols: pragmaColumns[pragma], maxArgs: 1}
	if pragmaArg[pragma] {
		fn.minArgs = 1
	}
	fn.xrows = func(x *execCtx, args []any, emit func([]any) (bool, error)) error {
		st := &sql.Pragma{Name: pragma, Call: true}
		if len(args) > 0 {
			if args[0] == nil {
				return nil
			}
			st.Value = &sql.Literal{Value: args[0]}
			if strings.HasPrefix(pragma, "table_") || pragma == "index_list" || pragma == "foreign_key_list" {
				// In a join over sqlite_schema, names without rows are
				// just skipped.
				if n, ok := args[0].(string); ok && x.cat.table(n) == nil && x.cat.view(n) == nil {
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
func (x *execCtx) schemaObjects(auto bool) []schemaObject {
	var out []schemaObject
	tables := x.cat.TableNames()
	sort.Strings(tables)
	for _, n := range tables {
		t := x.cat.table(n)
		cl := x.cat.closure(n)
		o := schemaObject{"table", t.Name, t.Name, t.createSQL(), int64(t.Root)}
		if cl != nil {
			o.typ, o.table, o.sql = "closure", cl.Source, x.cat.DescribeClosure(n)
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
	views := x.cat.ViewNames()
	sort.Strings(views)
	for _, n := range views {
		out = append(out, schemaObject{"view", n, n, x.cat.DescribeView(n), 0})
	}
	for _, n := range x.cat.TriggerNames() {
		out = append(out, schemaObject{"trigger", n, x.cat.trigger(n).Table, x.cat.DescribeTrigger(n), 0})
	}
	return out
}
