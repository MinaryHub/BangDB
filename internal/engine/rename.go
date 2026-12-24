package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
)

// Views and triggers are stored as text. When a table or a column is renamed,
// its name is replaced in the texts that use it. The replacement is made only
// where the name cannot stand for anything else, and a rename that would
// leave a view or trigger without its table or column fails.

type rename struct {
	table    string // the table's name before the rename
	column   bool   // a column of the table is renamed, not the table
	old, new string
}

// renameInSchema applies r to the views and triggers after the table itself
// has been changed. before holds the views that worked until then.
func (x *execCtx) renameInSchema(r rename, before map[string]*Table) error {
	fail := func(what, name string, err error) error {
		return fmt.Errorf("bangdb: cannot rename %s: %s %s %w (drop the %s first)", r.old, what, name, trimBangdb(err), what)
	}
	views := x.cat.ViewNames()
	for _, name := range views {
		v := x.cat.view(name)
		text, err := x.renameInText(r, v.SQL, "")
		if err != nil {
			return fail("view", name, err)
		}
		if text == v.SQL || before[name] == nil {
			continue
		}
		c := &View{Name: v.Name, Columns: v.Columns, SQL: text}
		if err := c.prepare(); err != nil {
			return fail("view", name, err)
		}
		t, err := x.viewShape(c)
		if err != nil {
			return fail("view", name, errNoLonger(err))
		}
		// The view's own column names stay.
		if names := columnNames(before[name]); !slices.Equal(names, columnNames(t)) {
			c.Columns = names
		}
		x.cat.views[strings.ToLower(name)] = c
		if err := saveEntry(x.v, viewKey(name), c); err != nil {
			return err
		}
	}
	if name, err := x.brokenView(before); err != nil { // e.g. a view on a view with SELECT *
		return fail("view", name, err)
	}
	for _, name := range x.cat.TriggerNames() {
		tr := x.cat.trigger(name)
		text, err := x.renameInText(r, tr.SQL, tr.Table)
		if err != nil {
			return fail("trigger", name, err)
		}
		if text == tr.SQL {
			continue
		}
		c := &Trigger{Name: tr.Name, Table: tr.Table, SQL: text}
		if !r.column && strings.EqualFold(tr.Table, r.old) {
			c.Table = r.new
		}
		if err := c.prepare(); err != nil {
			return fail("trigger", name, err)
		}
		x.cat.triggers[strings.ToLower(name)] = c
		if err := saveEntry(x.v, triggerKey(name), c); err != nil {
			return err
		}
	}
	return nil
}

func columnNames(t *Table) []string {
	var names []string
	for _, c := range t.Columns {
		names = append(names, c.Name)
	}
	return names
}

// workingViews returns the shapes of the views that can be computed.
func (x *execCtx) workingViews() map[string]*Table {
	out := map[string]*Table{}
	for _, name := range x.cat.ViewNames() {
		if t, err := x.viewShape(x.cat.view(name)); err == nil {
			out[name] = t
		}
	}
	return out
}

func errNoLonger(err error) error { return fmt.Errorf("would no longer work: %w", trimBangdb(err)) }

// brokenView returns one of the views in before that cannot be computed any
// more, and why.
func (x *execCtx) brokenView(before map[string]*Table) (string, error) {
	for _, name := range x.cat.ViewNames() {
		if before[name] != nil {
			if _, err := x.viewShape(x.cat.view(name)); err != nil {
				return name, errNoLonger(err)
			}
		}
	}
	return "", nil
}

// renameInText applies r to the text of a view, or of a trigger on table on.
// Every use of the old name is replaced, aliases included, which is right if
// the new name is not used yet and no other table there has such a column.
func (x *execCtx) renameInText(r rename, src, on string) (string, error) {
	ids, err := sql.Idents(src)
	if err != nil {
		return "", err
	}
	uses := func(name string) bool {
		return strings.EqualFold(on, name) || slices.ContainsFunc(ids, func(id sql.Ident) bool { return strings.EqualFold(id.Name, name) })
	}
	if strings.EqualFold(r.old, r.new) || !uses(r.old) || !uses(r.table) {
		return src, nil
	}
	if uses(r.new) {
		return "", fmt.Errorf("already uses the name %s", r.new)
	}
	check := func(table string, cols []Column) error {
		if r.column && strings.EqualFold(table, r.table) || !uses(table) && !strings.EqualFold(table, r.new) {
			return nil
		}
		for _, c := range cols {
			if strings.EqualFold(c.Name, r.old) || r.column && strings.EqualFold(c.Name, r.new) {
				return fmt.Errorf("also uses %s, which has a column %s", table, c.Name)
			}
		}
		return nil
	}
	for _, t := range x.cat.tables {
		if err := check(t.Name, t.Columns); err != nil {
			return "", err
		}
	}
	for _, v := range x.cat.views {
		if !uses(v.Name) {
			continue
		}
		if t, err := x.viewShape(v); err == nil {
			if err := check(v.Name, t.Columns); err != nil {
				return "", err
			}
		}
	}
	var b strings.Builder
	pos := 0
	for _, id := range ids {
		if !strings.EqualFold(id.Name, r.old) || r.column && id.Call { // a function
			continue
		}
		b.WriteString(src[pos:id.Start])
		b.WriteString(sql.QuoteIdent(r.new))
		pos = id.End
	}
	b.WriteString(src[pos:])
	return b.String(), nil
}
