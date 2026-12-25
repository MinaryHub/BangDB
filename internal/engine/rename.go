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
	t        *Table // the table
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
	for _, v := range x.viewsNaming(r) {
		name := v.Name
		text, err := x.renameInText(r, v.SQL, nil, v.temp)
		if err != nil {
			return fail("view", name, err)
		}
		if text == v.SQL || before[v.key()] == nil {
			continue
		}
		c := &View{Name: v.Name, Columns: v.Columns, SQL: text, temp: v.temp}
		if err := c.prepare(); err != nil {
			return fail("view", name, err)
		}
		t, err := x.viewShape(c)
		if err != nil {
			return fail("view", name, errNoLonger(err))
		}
		// The view's own column names stay.
		if names := columnNames(before[v.key()]); !slices.Equal(names, columnNames(t)) {
			c.Columns = names
		}
		x.cat.part(v.temp).views[strings.ToLower(name)] = c
		if err := x.save(v.temp, viewKey(name), c); err != nil {
			return err
		}
	}
	if name, err := x.brokenView(before); err != nil { // e.g. a view on a view with SELECT *
		return fail("view", name, err)
	}
	for _, tr := range x.triggersNaming(r) {
		name := tr.Name
		text, err := x.renameInText(r, tr.SQL, tr, tr.temp)
		if err != nil {
			return fail("trigger", name, err)
		}
		if text == tr.SQL {
			continue
		}
		c := &Trigger{Name: tr.Name, Table: tr.Table, SQL: text, temp: tr.temp, onTemp: tr.onTemp}
		if !r.column && tr.onTemp == r.t.temp && strings.EqualFold(tr.Table, r.old) {
			c.Table = r.new
		}
		if err := c.prepare(); err != nil {
			return fail("trigger", name, err)
		}
		x.cat.part(tr.temp).triggers[strings.ToLower(name)] = c
		if err := x.save(tr.temp, triggerKey(name), c); err != nil {
			return err
		}
	}
	return nil
}

// viewsNaming returns the views, and triggersNaming the triggers, that can use
// the table: those of the database do not see TEMP tables.
func (x *execCtx) viewsNaming(r rename) []*View {
	var out []*View
	for _, s := range x.cat.parts() {
		if s.temp || !r.t.temp {
			out = append(out, s.sortedViews()...)
		}
	}
	return out
}

func (x *execCtx) triggersNaming(r rename) []*Trigger {
	var out []*Trigger
	for _, s := range x.cat.parts() {
		if s.temp || !r.t.temp {
			out = append(out, s.sortedTriggers()...)
		}
	}
	return out
}

// usesTable reports whether a TEMP view or trigger uses the table of r. It
// fails if it also uses the other table of that name, the TEMP or the main
// one.
func (x *execCtx) usesTable(r rename, src string, ids []sql.Ident, tr *Trigger) (bool, error) {
	hidden := r.t.temp || x.cat.temp.table(r.table) != nil || x.cat.temp.view(r.table) != nil
	var mine, other bool
	for i, id := range ids {
		if !strings.EqualFold(id.Name, r.table) {
			continue
		}
		temp := hidden
		switch {
		case tr != nil && id.Start == tr.def.TablePos:
			temp = tr.onTemp
		case i > 0 && strings.TrimSpace(src[ids[i-1].End:id.Start]) == ".":
			if q := ids[i-1].Name; strings.EqualFold(q, "main") || strings.EqualFold(q, "temp") {
				temp = strings.EqualFold(q, "temp")
			}
		}
		mine = mine || temp == r.t.temp
		other = other || temp != r.t.temp
	}
	if mine && other {
		return false, fmt.Errorf("uses both main.%s and temp.%[1]s", r.table)
	}
	return mine, nil
}

func (v *View) key() string {
	if v.temp {
		return "\x00" + v.Name
	}
	return v.Name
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
	for _, s := range x.cat.parts() {
		for _, v := range s.views {
			if t, err := x.viewShape(v); err == nil {
				out[v.key()] = t
			}
		}
	}
	return out
}

func errNoLonger(err error) error { return fmt.Errorf("would no longer work: %w", trimBangdb(err)) }

// brokenView returns one of the views in before that cannot be computed any
// more, and why.
func (x *execCtx) brokenView(before map[string]*Table) (string, error) {
	for _, s := range x.cat.parts() {
		for _, v := range s.sortedViews() {
			if before[v.key()] != nil {
				if _, err := x.viewShape(v); err != nil {
					return v.Name, errNoLonger(err)
				}
			}
		}
	}
	return "", nil
}

// renameInText applies r to the text of a view, or of trigger tr; temp marks
// TEMP ones.
// Every use of the old name is replaced, aliases included, which is right if
// the new name is not used yet and no other table there has such a column.
func (x *execCtx) renameInText(r rename, src string, tr *Trigger, temp bool) (string, error) {
	ids, err := sql.Idents(src)
	if err != nil {
		return "", err
	}
	if tr != nil { // not its own name
		ids = slices.DeleteFunc(ids, func(id sql.Ident) bool { return id.Start < tr.def.TablePos && id.Start == len("CREATE TRIGGER ") })
	}
	uses := func(name string) bool {
		return slices.ContainsFunc(ids, func(id sql.Ident) bool { return strings.EqualFold(id.Name, name) })
	}
	if strings.EqualFold(r.old, r.new) || !uses(r.old) || !uses(r.table) {
		return src, nil
	}
	if temp {
		if ok, err := x.usesTable(r, src, ids, tr); err != nil || !ok {
			return src, err
		}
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
	for _, s := range x.cat.parts() {
		if s.temp && !temp {
			continue
		}
		for _, t := range s.tables {
			if err := check(t.Name, t.Columns); err != nil {
				return "", err
			}
		}
		for _, v := range s.views {
			if !uses(v.Name) {
				continue
			}
			if t, err := x.viewShape(v); err == nil {
				if err := check(v.Name, t.Columns); err != nil {
					return "", err
				}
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
