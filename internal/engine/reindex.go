package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
)

// The entries of an expression index or a partial index depend on how
// expressions are evaluated. indexSem is the version of those rules that new
// indexes are built with. An index from a file with older rules is not used
// by queries if its expressions could now give another result (Index.stale);
// the first statement that changes data rebuilds it. Version 1 follows
// SQLite in comparisons between types, CAST, SUBSTR, ROUND and others.
const indexSem = 1

func (ix *Index) dependsOnRules() bool { return ix.Where != "" || ix.hasExpr() }

// sameInOldRules reports whether e has always been evaluated in the same way:
// columns, literals, comparisons between a column and a value of its own type,
// and some functions of text.
func sameInOldRules(t *Table, e sql.Expr) bool {
	class := func(e sql.Expr) byte { // of values: number, text, or ? for unknown
		switch x := e.(type) {
		case *sql.ColumnRef:
			if i := t.ColIndex(x.Name); i >= 0 {
				switch t.Columns[i].Type {
				case "INTEGER", "REAL":
					return 'n'
				case "TEXT":
					return 't'
				}
			}
		case *sql.Literal:
			switch x.Value.(type) {
			case int64, float64:
				return 'n'
			case string:
				return 't'
			}
		case *sql.Func:
			if x.Name == "LOWER" || x.Name == "UPPER" {
				return 't'
			}
		}
		return '?'
	}
	same := true
	walk(e, func(n sql.Expr) {
		switch x := n.(type) {
		case *sql.ColumnRef, *sql.Literal, *sql.IsNull:
		case *sql.Unary:
			same = same && x.Op == "NOT"
		case *sql.Binary:
			switch x.Op {
			case "AND", "OR":
			case "=", "!=", "<", "<=", ">", ">=":
				same = same && class(x.L) == class(x.R) && class(x.L) != '?'
			default:
				same = false
			}
		case *sql.Func:
			if x.Name == "LOWER" || x.Name == "UPPER" {
				same = same && class(x.Args[0]) == 't'
			} else {
				same = false
			}
		default:
			same = false
		}
	})
	return same
}

// checkRules sets stale. It is called when an index is linked to t.
func (ix *Index) checkRules(t *Table) {
	ix.stale = false
	if ix.Sem >= indexSem || !ix.dependsOnRules() {
		return
	}
	for _, src := range append([]string{ix.Where}, ix.Exprs...) {
		if src == "" {
			continue
		}
		if e, err := sql.ParseExpr(src); err != nil || !sameInOldRules(t, e) {
			ix.stale = true
		}
	}
}

// refreshIndexes rebuilds stale indexes before data changes.
func (x *execCtx) refreshIndexes() error {
	var stale []*Index
	for _, ix := range x.cat.indexes { // TEMP indexes never are
		if ix.stale {
			stale = append(stale, ix)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	if err := x.rebuildIndexes(stale); err != nil {
		return fmt.Errorf("bangdb: an index made by an older version has to be rebuilt (DROP INDEX removes it instead): %w", trimBangdb(err))
	}
	return nil
}

// rebuildIndexes fills indexes again from the rows of their tables.
func (x *execCtx) rebuildIndexes(list []*Index) error {
	for _, old := range list {
		x.mutableCatalog(old.temp)
		ix := x.cat.part(old.temp).index(old.Name)
		if err := ix.kind.DropIndex(x.pages(ix.temp), ix.Root); err != nil {
			return err
		}
		if err := x.addIndex(ix); err != nil {
			return fmt.Errorf("bangdb: index %s: %w", ix.Name, trimBangdb(err))
		}
	}
	for _, s := range x.cat.parts() {
		if slices.ContainsFunc(list, func(ix *Index) bool { return ix.temp == s.temp }) {
			s.link()
		}
	}
	return nil
}

// addLostKeys creates the missing indexes of the keys of t, or of all tables.
func (x *execCtx) addLostKeys(t *Table, all bool) (bool, error) {
	added := false
	for _, u := range x.cat.tables {
		if u != t && !all {
			continue
		}
		for _, k := range u.lostKeys() {
			if !added {
				x.mutableCatalog(false)
				added = true
			}
			if err := x.addAutoIndex(x.cat.schema.table(u.Name), k, ""); err != nil {
				return false, fmt.Errorf("bangdb: cannot enforce the constraint on (%s): %w", strings.Join(k, ", "), trimBangdb(err))
			}
		}
	}
	if added {
		x.cat.schema.link()
	}
	return added, nil
}

// reindex is REINDEX [table | index].
func (x *execCtx) reindex(st *sql.Reindex) error {
	var list []*Index
	t := x.cat.findTable(st.Schema, st.Name)
	for _, s := range x.cat.parts() {
		if st.Schema != "" && s.temp != (st.Schema == "temp") {
			continue
		}
		for _, ix := range s.indexes {
			if st.Name == "" || t != nil && ix.table == t || t == nil && strings.EqualFold(ix.Name, st.Name) {
				list = append(list, ix)
			}
		}
	}
	added, err := x.addLostKeys(t, st.Name == "")
	if err != nil {
		return err
	}
	if len(list) == 0 && !added {
		switch strings.ToUpper(st.Name) {
		case "", "NOCASE", "RTRIM", "BINARY": // REINDEX collation: they never change
			return nil
		}
		if t == nil {
			return fmt.Errorf("bangdb: no such table or index: %s", st.Name)
		}
		return nil
	}
	return x.rebuildIndexes(list)
}
