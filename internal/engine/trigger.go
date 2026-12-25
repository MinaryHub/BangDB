package engine

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// Triggers: CREATE TRIGGER name {BEFORE|AFTER} {INSERT|UPDATE [OF cols]|
// DELETE} ON table [FOR EACH ROW] [WHEN cond] BEGIN stmt; ... END.
//
// They run for every row an INSERT, UPDATE or DELETE statement (including
// UPSERT's update) changes, inside the statement: a failing trigger fails
// the statement. NEW.col and OLD.col name the row after and before the
// change (NEW for INSERT and UPDATE, OLD for UPDATE and DELETE).
// RAISE(ABORT|FAIL|ROLLBACK, 'message') fails the statement (see haltError);
// RAISE(IGNORE) in a BEFORE trigger skips the row. Rows changed by foreign
// key actions (CASCADE, SET NULL, SET DEFAULT) fire the triggers of their
// table, rows removed by OR REPLACE do not.
//
// INSTEAD OF triggers on a view run in place of the change.

// Trigger is a catalog entry.
type Trigger struct {
	Name  string `json:"name"`
	Table string `json:"table"`
	SQL   string `json:"sql"` // the CREATE TRIGGER statement

	def    *sql.CreateTrigger
	temp   bool // a TEMP trigger
	onTemp bool // its table is a TEMP one
}

// on reports whether tr is a trigger of t.
func (tr *Trigger) on(t *Table) bool {
	return tr.onTemp == t.temp && strings.EqualFold(tr.Table, t.Name)
}

func triggerKey(name string) []byte { return []byte("g\x00" + strings.ToLower(name)) }

func (tr *Trigger) prepare() error {
	stmts, n, err := sql.Parse(tr.SQL)
	if err != nil {
		return fmt.Errorf("bangdb: trigger %s: %w", tr.Name, err)
	}
	if n > 0 {
		return errors.New("bangdb: parameters are not allowed in triggers")
	}
	def, ok := stmts[0].(*sql.CreateTrigger)
	if !ok || len(stmts) != 1 {
		return fmt.Errorf("bangdb: trigger %s: not a CREATE TRIGGER statement", tr.Name)
	}
	tr.def, tr.SQL = def, def.SQL // older versions kept a TEMP that they ignored
	return nil
}

func (c *schema) trigger(name string) *Trigger { return c.triggers[strings.ToLower(name)] }

// TriggerNames returns the names of all triggers.
func (c *schema) TriggerNames() []string {
	var out []string
	for _, tr := range c.triggers {
		out = append(out, tr.Name)
	}
	sort.Strings(out)
	return out
}

// DescribeTrigger returns the CREATE TRIGGER statement of a trigger.
func (c *schema) DescribeTrigger(name string) string {
	if tr := c.trigger(name); tr != nil {
		return tr.SQL + ";"
	}
	return ""
}

// tableTriggers returns t's triggers for one timing and event, by name; TEMP
// triggers come first.
func (c *Catalog) tableTriggers(t *Table, timing, event string) []*Trigger {
	var out []*Trigger
	for _, s := range c.parts() {
		for _, tr := range s.triggers {
			if tr.on(t) && tr.def.Timing == timing && tr.def.Event == event {
				out = append(out, tr)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i], out[j]; a.temp != b.temp {
			return a.temp
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// withTemp returns the catalog with the TEMP objects of the session, which
// x.cat does not have inside the views and triggers of the database.
func (x *execCtx) withTemp() *Catalog {
	if x.cat.temp == nil && x.tx != nil && x.tx.cat.temp != nil {
		return x.tx.cat
	}
	return x.cat
}

func (x *execCtx) createTrigger(st *sql.CreateTrigger) error {
	temp, err := isTemp(st.Temp, st.Schema)
	if err != nil {
		return err
	}
	// Without TEMP, the trigger belongs to the schema of its table, which it
	// can only name.
	in := st.TableSchema
	if in == "" && !temp && st.Schema != "" {
		in = st.Schema
	}
	t, v := x.cat.findTable(in, st.Table), x.cat.findView(in, st.Table)
	if v != nil && v.temp || t != nil && t.temp {
		if st.Schema == "main" {
			return fmt.Errorf("bangdb: trigger %s must be in the schema of its table", st.Name)
		}
		temp = true
	}
	if x.cat.part(temp).trigger(st.Name) != nil {
		if st.IfNotExists {
			return nil
		}
		return fmt.Errorf("bangdb: trigger %s already exists", st.Name)
	}
	if v != nil {
		if st.Timing != "INSTEAD OF" {
			return fmt.Errorf("bangdb: cannot create a %s trigger on view %s (use INSTEAD OF)", st.Timing, v.Name)
		}
		if t, err = x.viewShape(v); err != nil {
			return err
		}
	} else if t == nil {
		return fmt.Errorf("bangdb: no such table: %s", st.Table)
	} else if st.Timing == "INSTEAD OF" {
		return fmt.Errorf("bangdb: cannot create an INSTEAD OF trigger on table %s (it is not a view)", t.Name)
	}
	for _, c := range st.Columns {
		if t.ColIndex(c) < 0 {
			return fmt.Errorf("bangdb: no such column: %s.%s", t.Name, c)
		}
	}
	tr := &Trigger{Name: st.Name, Table: t.Name, SQL: st.SQL, temp: temp, onTemp: t.temp}
	if err := tr.prepare(); err != nil {
		return err
	}
	x.mutableCatalog(temp)
	x.cat.part(temp).triggers[strings.ToLower(tr.Name)] = tr
	return x.save(temp, triggerKey(tr.Name), tr)
}

func (x *execCtx) dropTrigger(st *sql.DropTrigger) error {
	tr := x.cat.findTrigger(st.Schema, st.Name)
	if tr == nil {
		if st.IfExists {
			return nil
		}
		return fmt.Errorf("bangdb: no such trigger: %s", st.Name)
	}
	x.mutableCatalog(tr.temp)
	delete(x.cat.part(tr.temp).triggers, strings.ToLower(tr.Name))
	return x.forget(tr.temp, triggerKey(tr.Name))
}

// dropTriggersOf removes the triggers of a dropped table or view.
func (x *execCtx) dropTriggersOf(temp bool, name string) error {
	t := &Table{Name: name, temp: temp}
	for _, s := range x.cat.parts() {
		for key, tr := range s.triggers {
			if !tr.on(t) {
				continue
			}
			x.mutableCatalog(tr.temp)
			delete(x.cat.part(tr.temp).triggers, key)
			if err := x.forget(tr.temp, triggerKey(tr.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// errIgnoreRow is RAISE(IGNORE): skip the current row.
var errIgnoreRow = errors.New("bangdb: RAISE(IGNORE) outside a trigger")

// raiseError is RAISE(ABORT|FAIL|ROLLBACK, message).
type raiseError struct{ msg string }

func (e *raiseError) Error() string        { return "bangdb: " + e.msg }
func (e *raiseError) Is(target error) bool { return target == ErrConstraint }

const maxTriggerDepth = 32

// firing is the list of triggers whose bodies are running, from the inside
// out. A trigger is not fired by its own body, directly or through other
// triggers, unless PRAGMA recursive_triggers is on.
type firing struct {
	tr    *Trigger
	outer *firing
}

func (f *firing) has(tr *Trigger) bool {
	for ; f != nil; f = f.outer {
		if f.tr == tr {
			return true
		}
	}
	return false
}

func (x *execCtx) recursiveTriggers() bool { return x.session != nil && x.session.recursive.Load() }

// fireTriggers runs t's triggers for an event on one row. old and new are
// the row before and after the change (nil when there is none); set lists
// the columns an UPDATE assigns (for UPDATE OF). It returns errIgnoreRow
// when a BEFORE trigger raised IGNORE. or is the conflict handling of the
// statement (OR IGNORE, ...), which also applies to those in the trigger.
func (x *execCtx) fireTriggers(t *Table, timing, event, or string, oldID int64, old []any, newID int64, newRow []any, set []int) error {
	cat := x.withTemp()
	if len(cat.triggers) == 0 && cat.temp == nil {
		return nil
	}
	triggers := cat.tableTriggers(t, timing, event)
	if len(triggers) == 0 {
		return nil
	}
	if x.triggerDepth >= maxTriggerDepth {
		return errors.New("bangdb: too many levels of trigger recursion")
	}
	// NEW and OLD are an enclosing "row" of the trigger's statements.
	n := len(t.Columns) + 1
	sc := &scope{cols: append(tableScope(t, "old", 0, true), tableScope(t, "new", 1, true)...)}
	cur := &env{row: make([]any, 2*n), args: x.args, x: x}
	if old != nil {
		copy(cur.row, padRow(t, old))
		cur.row[n-1] = oldID
	}
	if newRow != nil {
		copy(cur.row[n:], padRow(t, newRow))
		cur.row[2*n-1] = newID
	}
	outer := &outerCtx{sc: sc, cur: cur}
	if s := x.session; s != nil {
		// last_insert_rowid() and changes() inside a trigger are about its
		// own statements.
		id, n := s.lastID.Load(), s.changes.Load()
		defer func() { s.lastID.Store(id); s.changes.Store(n) }()
	}
	for _, tr := range triggers {
		def := tr.def
		if len(def.Columns) > 0 && set != nil {
			hit := false
			for _, name := range def.Columns {
				for _, c := range set {
					hit = hit || strings.EqualFold(t.Columns[c].Name, name)
				}
			}
			if !hit {
				continue
			}
		}
		if !x.recursiveTriggers() && x.firing.has(tr) {
			continue
		}
		y := *x // the trigger's statements run in this statement's transaction
		y.outer, y.triggerDepth, y.args, y.or = outer, x.triggerDepth+1, nil, or
		if y.cat = cat; !tr.temp {
			y.cat = cat.main()
		}
		y.firing = &firing{tr, x.firing}
		y.lastTable, y.plans, y.ctes, y.shared = nil, nil, nil, nil
		if def.When != nil {
			c := &compiler{x: &y, sc: &scope{outer: outer}}
			f, err := c.compile(def.When)
			if err != nil {
				return fmt.Errorf("bangdb: trigger %s: %w", tr.Name, err)
			}
			v, err := f(y.newEnv(0))
			if err != nil {
				return triggerErr(tr, err)
			}
			if ok, _ := value.Truthy(v); !ok {
				continue
			}
		}
		for _, s := range def.Body {
			if _, err := y.exec(s); err != nil {
				return triggerErr(tr, err)
			}
		}
	}
	return nil
}

// afterTriggers fires AFTER triggers; RAISE(IGNORE) there ends the
// trigger without effect on the row, which is already written.
func (x *execCtx) afterTriggers(t *Table, event, or string, oldID int64, old []any, newID int64, newRow []any, set []int) error {
	err := x.fireTriggers(t, "AFTER", event, or, oldID, old, newID, newRow, set)
	if errors.Is(err, errIgnoreRow) {
		return nil
	}
	return err
}

func (x *execCtx) hasTriggers(t *Table) bool {
	for _, s := range x.withTemp().parts() {
		for _, tr := range s.triggers {
			if tr.on(t) {
				return true
			}
		}
	}
	return false
}

func triggerErr(tr *Trigger, err error) error {
	var re *raiseError
	if errors.Is(err, errIgnoreRow) || errors.As(err, &re) {
		return err
	}
	return fmt.Errorf("bangdb: trigger %s: %w", tr.Name, err)
}

// compileRaise compiles RAISE(IGNORE) and RAISE(ABORT|FAIL|ROLLBACK, msg).
func (c *compiler) compileRaise(f *sql.Func) (evalFn, error) {
	kind := ""
	if len(f.Args) > 0 {
		if r, ok := f.Args[0].(*sql.ColumnRef); ok && r.Table == "" {
			kind = strings.ToUpper(r.Name)
		}
	}
	switch kind {
	case "IGNORE":
		if len(f.Args) != 1 {
			return nil, errors.New("bangdb: RAISE(IGNORE) takes no message")
		}
		return func(*env) (any, error) { return nil, errIgnoreRow }, nil
	case "ABORT", "FAIL", "ROLLBACK":
		if len(f.Args) != 2 {
			return nil, fmt.Errorf("bangdb: RAISE(%s, message) needs a message", kind)
		}
		msg, err := c.compile(f.Args[1])
		if err != nil {
			return nil, err
		}
		return func(e *env) (any, error) {
			m, err := msg(e)
			if err != nil {
				return nil, err
			}
			return nil, halt(kind, &raiseError{value.ToString(m)})
		}, nil
	}
	return nil, errors.New("bangdb: RAISE needs IGNORE, ABORT, FAIL or ROLLBACK")
}
