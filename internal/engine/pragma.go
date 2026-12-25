package engine

import (
	"fmt"
	"sort"
	"strings"

	"github.com/knoxxr/bangdb/internal/pager"
	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// metaUserVersion is the header meta slot of PRAGMA user_version.
const metaUserVersion = 3

// metaApplicationID is the slot of PRAGMA application_id.
const metaApplicationID = 4

// noPragmas are settings of SQLite that BangDB has no use for: reading them
// gives nothing, and setting them is accepted so that programs written for
// SQLite keep working.
var noPragmas = map[string]bool{"analysis_limit": true, "auto_vacuum": true, "automatic_index": true, "busy_timeout": true,
	"cache_size": true, "cache_spill": true, "case_sensitive_like": true, "cell_size_check": true, "checkpoint_fullfsync": true,
	"fullfsync": true, "ignore_check_constraints": true, "incremental_vacuum": true, "journal_size_limit": true,
	"legacy_alter_table": true, "locking_mode": true, "mmap_size": true, "optimize": true, "query_only": true,
	"read_uncommitted": true, "reverse_unordered_selects": true, "secure_delete": true,
	"shrink_memory": true, "soft_heap_limit": true, "synchronous": true, "temp_store": true, "threads": true,
	"trusted_schema": true, "wal_autocheckpoint": true, "wal_checkpoint": true, "writable_schema": true}

// refusedPragmas may not be turned on: ignoring them would change what a
// program relies on.
var refusedPragmas = map[string]bool{"case_sensitive_like": true, "ignore_check_constraints": true, "query_only": true, "writable_schema": true}

// pragma runs PRAGMA statements, mostly as in SQLite:
//
//	user_version [= n]    schema version kept for the application (migrations)
//	application_id [= n]  a number that identifies the application's files
//	table_list            tables and views with their storage kind
//	table_info(t)         columns of t (table_xinfo: with hidden ones)
//	index_list(t)         indexes of t
//	index_info(i)         columns of index i (index_xinfo: with collation)
//	foreign_key_list(t)   foreign keys of t
//	schema [(name)]       the CREATE statements of everything (or of one table
//	                      with its indexes and triggers, or one view)
//	integrity_check       "ok" or the problems found (also quick_check)
//	foreign_key_check [(t)]     rows without a parent
//	foreign_keys [= on]         always on (1)
//	defer_foreign_keys [= on]   check foreign keys at COMMIT in this transaction
//	recursive_triggers [= on]   triggers may fire themselves (in this session)
//	journal_mode [= wal]        always "wal"
//	page_count, page_size, encoding, data_version
//	collation_list, database_list, function_list, pragma_list
func (x *execCtx) pragma(st *sql.Pragma) (Result, error) {
	one := func(name string, v any) (Result, error) {
		return Result{Columns: []string{name}, Rows: [][]any{{v}}}, nil
	}
	arg := func() (any, error) {
		if st.Value == nil {
			return nil, fmt.Errorf("bangdb: PRAGMA %s needs an argument", st.Name)
		}
		f, err := (&compiler{x: x}).compile(st.Value)
		if err != nil {
			return nil, err
		}
		return f(x.newEnv(0))
	}
	list := func() Result { return Result{Columns: pragmaColumns[st.Name]} }
	setting := st.Value != nil && !st.Call
	if noPragmas[st.Name] {
		if refusedPragmas[st.Name] && st.Value != nil {
			v, err := arg()
			if err != nil {
				return Result{}, err
			}
			if on, _ := pragmaBool(v); on {
				return Result{}, fmt.Errorf("bangdb: PRAGMA %s is not supported", st.Name)
			}
		}
		return Result{}, nil
	}
	switch st.Name {
	case "user_version", "application_id":
		slot, temp := metaUserVersion, st.Schema == "temp"
		if st.Name == "application_id" {
			slot = metaApplicationID
		}
		if !setting {
			if temp && x.tv == nil {
				return one(st.Name, int64(0))
			}
			return one(st.Name, int64(int32(x.pages(temp).Meta(slot))))
		}
		v, err := arg()
		if err != nil {
			return Result{}, err
		}
		n, ok := v.(int64)
		if !ok || n < -1<<31 || n >= 1<<31 {
			return Result{}, fmt.Errorf("bangdb: %s must be a 32-bit integer", st.Name)
		}
		if temp {
			x.mutableCatalog(true)
		}
		x.pages(temp).SetMeta(slot, uint32(int32(n)))
		return Result{}, nil
	case "foreign_keys":
		if setting {
			v, err := arg()
			if err != nil {
				return Result{}, err
			}
			if on, _ := pragmaBool(v); !on {
				return Result{}, fmt.Errorf("bangdb: foreign keys are always enforced and cannot be turned off")
			}
		}
		return one("foreign_keys", int64(1))
	case "defer_foreign_keys":
		if setting {
			v, err := arg()
			if err != nil {
				return Result{}, err
			}
			x.tx.deferAllFKs, _ = pragmaBool(v)
			return Result{}, nil
		}
		return one("defer_foreign_keys", boolInt(x.tx != nil && x.tx.deferAllFKs))
	case "recursive_triggers":
		if setting {
			v, err := arg()
			if err != nil {
				return Result{}, err
			}
			if on, ok := pragmaBool(v); ok && x.session != nil {
				x.session.recursive.Store(on)
			}
			return Result{}, nil
		}
		return one("recursive_triggers", boolInt(x.recursiveTriggers()))
	case "journal_mode":
		return one("journal_mode", "wal") // the only mode; setting another is ignored, as SQLite reports
	case "encoding":
		return one("encoding", "UTF-8")
	case "page_size":
		return one("page_size", int64(pager.PageSize))
	case "page_count":
		return one("page_count", int64(x.v.PageCount()))
	case "integrity_check", "quick_check":
		problems := x.integrityCheck()
		res := Result{Columns: []string{st.Name}}
		if len(problems) == 0 {
			res.Rows = [][]any{{"ok"}}
		}
		for _, p := range problems {
			res.Rows = append(res.Rows, []any{p})
		}
		return res, nil
	case "schema":
		want := ""
		if st.Value != nil {
			v, err := arg()
			if err != nil {
				return Result{}, err
			}
			want, _ = v.(string)
		}
		res := list()
		for _, o := range x.schemaObjects(x.cat.part(st.Schema == "temp"), false) {
			if want == "" || strings.EqualFold(want, o.name) || strings.EqualFold(want, o.table) {
				res.Rows = append(res.Rows, []any{o.typ, o.name, o.table, o.sql})
			}
		}
		if want != "" && len(res.Rows) == 0 {
			return Result{}, fmt.Errorf("bangdb: no such table or view: %s", want)
		}
		return res, nil
	case "table_list":
		res := list()
		for _, s := range x.cat.parts() {
			prefix := ""
			if s.temp {
				prefix = "temp "
			}
			for _, t := range s.tables {
				res.Rows = append(res.Rows, []any{t.Name, prefix + "table", kindName(t.Store), int64(len(t.Columns))})
			}
			for _, v := range s.views {
				res.Rows = append(res.Rows, []any{v.Name, prefix + "view", nil, nil})
			}
		}
		sort.Slice(res.Rows, func(i, j int) bool {
			a, b := res.Rows[i], res.Rows[j]
			return a[0].(string) < b[0].(string) || a[0] == b[0] && a[1].(string) < b[1].(string)
		})
		return res, nil
	case "table_info", "table_xinfo", "index_list", "foreign_key_list":
		v, err := arg()
		if err != nil {
			return Result{}, err
		}
		name, _ := v.(string)
		t := x.cat.findTable(st.Schema, name)
		if view := x.cat.findView(st.Schema, name); t == nil && view != nil {
			if t, err = x.viewShape(view); err != nil {
				return Result{}, err
			}
		}
		if t == nil {
			return Result{}, fmt.Errorf("bangdb: no such table: %v", v)
		}
		switch st.Name {
		case "table_info":
			return tableInfo(t), nil
		case "table_xinfo":
			res := tableInfo(t)
			res.Columns = pragmaColumns[st.Name]
			for i, c := range t.Columns {
				hidden := int64(0)
				if c.Generated != "" {
					hidden = 3 // as SQLite marks a STORED generated column
				}
				res.Rows[i] = append(res.Rows[i], hidden)
			}
			return res, nil
		case "foreign_key_list":
			res := list()
			action := func(s string) string {
				if s == "" {
					return "NO ACTION"
				}
				return s
			}
			for i, fk := range t.ForeignKeys {
				for k, c := range fk.Columns {
					var to any
					if k < len(fk.RefColumns) {
						to = fk.RefColumns[k]
					}
					res.Rows = append(res.Rows, []any{int64(i), int64(k), fk.RefTable, c, to, action(fk.OnUpdate), action(fk.OnDelete), "NONE"})
				}
			}
			return res, nil
		}
		res := list()
		ixs := append([]*Index(nil), t.indexes...)
		sort.Slice(ixs, func(i, j int) bool { return ixs[i].Name < ixs[j].Name })
		for i, ix := range ixs {
			origin := "c"
			if ix.Auto {
				origin = "u"
				if sameNames(ix.Columns, t.primaryKey()) {
					origin = "pk"
				}
			}
			res.Rows = append(res.Rows, []any{int64(i), ix.Name, boolInt(ix.Unique), origin, boolInt(ix.Where != "")})
		}
		return res, nil
	case "index_info", "index_xinfo":
		v, err := arg()
		if err != nil {
			return Result{}, err
		}
		name, _ := v.(string)
		ix, _ := x.cat.findIndex(st.Schema, name)
		if ix == nil {
			return Result{}, fmt.Errorf("bangdb: no such index: %v", v)
		}
		t := ix.table
		res := list()
		for i, c := range ix.cols {
			row := []any{int64(i), int64(-2), nil} // an expression, as SQLite reports it
			if c >= 0 {
				row = []any{int64(i), int64(c), t.Columns[c].Name}
			}
			if st.Name == "index_xinfo" {
				coll := ix.colls[i]
				if coll == "" {
					coll = "BINARY"
				}
				row = append(row, int64(0), coll, int64(1))
			}
			res.Rows = append(res.Rows, row)
		}
		if st.Name == "index_xinfo" { // the rowid ends every entry
			res.Rows = append(res.Rows, []any{int64(len(ix.cols)), int64(-1), nil, int64(0), "BINARY", int64(0)})
		}
		return res, nil
	case "foreign_key_check":
		var tables []*Table
		if st.Value != nil {
			v, err := arg()
			if err != nil {
				return Result{}, err
			}
			name, _ := v.(string)
			t := x.cat.findTable(st.Schema, name)
			if t == nil {
				return Result{}, fmt.Errorf("bangdb: no such table: %v", v)
			}
			tables = []*Table{t}
		} else {
			for _, s := range x.cat.parts() {
				tables = append(tables, s.sortedTables()...)
			}
		}
		res := list()
		for _, t := range tables {
			if len(t.ForeignKeys) == 0 {
				continue
			}
			err := x.scanAll(t, func(rowid int64, row []any) (bool, error) {
				for i := range t.ForeignKeys {
					fk := &t.ForeignKeys[i]
					ok, err := x.hasParent(t, fk, row)
					if err != nil {
						return false, err
					}
					if !ok {
						res.Rows = append(res.Rows, []any{t.Name, rowid, fk.RefTable, int64(i)})
					}
				}
				return true, nil
			})
			if err != nil {
				return Result{}, err
			}
		}
		return res, nil
	case "collation_list":
		res := list()
		for i, name := range []string{"BINARY", "NOCASE", "RTRIM"} {
			res.Rows = append(res.Rows, []any{int64(i), name})
		}
		return res, nil
	case "database_list":
		res := list()
		res.Rows = [][]any{{int64(0), "main", ""}}
		if x.cat.temp != nil {
			res.Rows = append(res.Rows, []any{int64(1), "temp", ""})
		}
		return res, nil
	case "function_list":
		res := list()
		res.Rows = x.functionList()
		return res, nil
	case "pragma_list":
		res := list()
		var names []string
		for name := range pragmaColumns {
			names = append(names, name)
		}
		names = append(names, "application_id", "defer_foreign_keys", "encoding", "foreign_keys", "journal_mode", "quick_check", "recursive_triggers")
		sort.Strings(names)
		for _, name := range names {
			res.Rows = append(res.Rows, []any{name})
		}
		return res, nil
	}
	return Result{}, fmt.Errorf("bangdb: unknown pragma %s", st.Name)
}

func tableInfo(t *Table) Result {
	res := Result{Columns: []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}}
	pk := t.primaryKey()
	for i, c := range t.Columns {
		pos := int64(0)
		for k, name := range pk {
			if strings.EqualFold(name, c.Name) {
				pos = int64(k + 1)
			}
		}
		typ := c.DeclType
		if typ == "" && c.Type != value.Any {
			typ = string(c.Type)
		}
		var dflt any
		if c.DefaultSQL != "" {
			dflt = c.DefaultSQL
		}
		res.Rows = append(res.Rows, []any{int64(i), c.Name, typ, boolInt(c.NotNull), dflt, pos})
	}
	return res
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func pragmaBool(v any) (bool, bool) {
	switch x := v.(type) {
	case int64:
		return x != 0, true
	case string:
		switch strings.ToLower(x) {
		case "on", "true", "yes", "full", "1":
			return true, true
		case "off", "false", "no", "0":
			return false, true
		}
	}
	return false, false
}
