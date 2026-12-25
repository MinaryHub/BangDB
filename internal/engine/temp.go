package engine

import (
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/knoxxr/bangdb/internal/pager"
)

// TEMP tables, views and triggers.
//
// They belong to a session: other sessions do not see them, and they are gone
// when it is closed. A session keeps them in a database of its own in memory
// (tempDB), so nothing about them is ever written to the file, and its catalog
// shows them together with the objects of the database (Catalog.temp).
//
// A statement works on two views, that of the database (execCtx.v) and that of
// the TEMP database (execCtx.tv); every table, index, view and trigger knows
// where it belongs. Both take part in transactions and savepoints. TEMP tables
// are changed under the write lock of the database as well, which keeps the
// statements that run on a DB directly, and share its session, apart.
//
// Names without a schema mean the TEMP object if there is one. The views and
// triggers of the database do not see TEMP objects, though.

// metaTempVersion is a meta slot of TEMP databases that changes with their
// catalog, so that every change of the catalog is a commit.
const metaTempVersion = 5

type tempDB struct {
	p *pager.Pager // its meta is the *schema

	// commit is locked while a commit becomes visible in both databases, and
	// for reading while a reader takes its snapshots of them.
	commit sync.RWMutex
	objs   *schema // of the latest commit (guarded by the write lock)

	mu     sync.Mutex
	joined *Catalog // see join
}

func newTempDB() *tempDB {
	t := &tempDB{p: pager.OpenMemory(), objs: newSchema(true)}
	t.p.SetMeta(t.objs)
	return t
}

// joinCatalog returns the catalog with the objects of the database (main,
// without TEMP objects) and those of temp.
func joinCatalog(main *Catalog, temp *schema) *Catalog {
	if temp == nil || temp.empty() {
		return main
	}
	return &Catalog{schema: main.schema, temp: temp, plain: main}
}

// join is joinCatalog for committed catalogs. It returns the same catalog as
// long as nothing changes, which the plan cache relies on.
func (t *tempDB) join(main *Catalog, temp *schema) *Catalog {
	t.mu.Lock()
	defer t.mu.Unlock()
	if j := t.joined; j == nil || j.plain != main || j.temp != temp {
		c := joinCatalog(main, temp)
		if c == main {
			return main
		}
		t.joined = c
	}
	return t.joined
}

// main returns the catalog without TEMP objects.
func (c *Catalog) main() *Catalog {
	if c.plain != nil {
		return c.plain
	}
	return c
}

// part returns the objects of the database or the TEMP objects. For TEMP it
// may be an empty schema that is not part of the catalog.
func (c *Catalog) part(temp bool) *schema {
	switch {
	case !temp:
		return c.schema
	case c.temp == nil:
		return newSchema(true)
	}
	return c.temp
}

// parts returns the schemas of the catalog, TEMP first.
func (c *Catalog) parts() []*schema {
	if c.temp == nil {
		return []*schema{c.schema}
	}
	return []*schema{c.temp, c.schema}
}

// holder returns the schema that a table or view called name is looked up in.
func (c *Catalog) holder(sch, name string) *schema {
	if sch == "temp" || sch == "" && c.temp != nil && (c.temp.table(name) != nil || c.temp.view(name) != nil) {
		return c.part(true)
	}
	return c.schema
}

func (c *Catalog) findTable(sch, name string) *Table { return c.holder(sch, name).table(name) }
func (c *Catalog) findView(sch, name string) *View   { return c.holder(sch, name).view(name) }

// findIndex and findTrigger return the schema as well, which is not nil.
func (c *Catalog) findIndex(sch, name string) (*Index, *schema) {
	for _, s := range c.parts() {
		if ix := s.index(name); ix != nil && (sch == "" || s.temp == (sch == "temp")) {
			return ix, s
		}
	}
	return nil, c.schema
}

func (c *Catalog) findTrigger(sch, name string) *Trigger {
	for _, s := range c.parts() {
		if tr := s.trigger(name); tr != nil && (sch == "" || s.temp == (sch == "temp")) {
			return tr
		}
	}
	return nil
}

func (s *schema) empty() bool { return len(s.tables)+len(s.views)+len(s.triggers) == 0 }

// sortedTables returns the tables by name.
func (s *schema) sortedTables() []*Table {
	out := make([]*Table, 0, len(s.tables))
	for _, t := range s.tables {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *Table) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *schema) sortedViews() []*View {
	out := make([]*View, 0, len(s.views))
	for _, v := range s.views {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b *View) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *schema) sortedTriggers() []*Trigger {
	out := make([]*Trigger, 0, len(s.triggers))
	for _, tr := range s.triggers {
		out = append(out, tr)
	}
	slices.SortFunc(out, func(a, b *Trigger) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// isTemp decides where CREATE puts its object.
func isTemp(temp bool, sch string) (bool, error) {
	if temp && sch == "main" {
		return false, errors.New("bangdb: the name of a TEMP object cannot be in the schema main")
	}
	return temp || sch == "temp", nil
}

// key identifies the table in the session, for maps.
func (t *Table) key() string {
	if t.temp {
		return "\x00" + strings.ToLower(t.Name)
	}
	return strings.ToLower(t.Name)
}

// pages returns the view with the pages of the database or the TEMP database.
func (x *execCtx) pages(temp bool) *pager.View {
	if temp {
		return x.tv
	}
	return x.v
}

// save and forget write the catalog entries of the database; the TEMP
// database only has its catalog in memory.
func (x *execCtx) save(temp bool, key []byte, obj any) error {
	if temp {
		return nil
	}
	return saveEntry(x.v, key, obj)
}

func (x *execCtx) forget(temp bool, key []byte) error {
	if temp {
		return nil
	}
	return deleteEntry(x.v, key)
}

// mutableCatalog makes sure that x.cat has a copy of the objects of the
// database, or of the TEMP objects, that the statement may change.
func (x *execCtx) mutableCatalog(temp bool) {
	if x.tx == nil {
		return
	}
	if !temp {
		if x.cat.schema == x.tx.cat.schema {
			x.cat = joinCatalogs(&Catalog{schema: x.cat.schema.clone()}, x.cat.temp)
		}
		return
	}
	x.tx.needTemp()
	x.tv = x.tx.tv
	if x.cat.temp == x.tx.cat.temp {
		x.cat = joinCatalogs(x.cat.main(), x.cat.part(true).clone())
	}
}

// joinCatalogs is joinCatalog for a statement that is going to add objects to
// temp, which may be empty.
func joinCatalogs(main *Catalog, temp *schema) *Catalog {
	if temp == nil {
		return main
	}
	return &Catalog{schema: main.schema, temp: temp, plain: main}
}

// withoutTemp runs a view or trigger of the database: x does not show TEMP
// objects until the returned function is called.
func (x *execCtx) withoutTemp() func() {
	cat := x.cat
	x.cat = cat.main()
	return func() { x.cat = cat }
}

// ---- transactions ----

// startTemp gives the transaction the TEMP database of its session, if there
// is one.
func (tx *Tx) startTemp() {
	if tx.temp = tx.session.temp.Load(); tx.temp != nil {
		tx.tv = tx.temp.p.NewView()
		tx.cat = tx.temp.join(tx.cat, tx.temp.objs)
	}
	tx.tempObjs = tx.cat.temp
}

// needTemp creates the TEMP database of the session.
func (tx *Tx) needTemp() {
	if tx.tv != nil {
		return
	}
	tx.temp = newTempDB()
	tx.session.temp.Store(tx.temp)
	tx.tv = tx.temp.p.NewView()
	for range tx.saves {
		tx.tv.Mark()
	}
	tx.tempSP = tx.tv.Savepoint()
}

// commitTemp commits the changes to the TEMP database. Readers of the session
// see them, and what the transaction changed in the database itself, once
// publish is called.
func (tx *Tx) commitTemp() (publish func(), err error) {
	nothing := func() {}
	if tx.tv == nil {
		return nothing, nil
	}
	objs := tx.cat.temp
	if objs != tx.tempObjs {
		tx.tv.SetMeta(metaTempVersion, tx.tv.Meta(metaTempVersion)+1)
	}
	if !tx.temp.p.Changed(tx.tv) {
		tx.tv.Discard()
		return nothing, nil
	}
	if objs == nil {
		objs = newSchema(true)
	}
	tx.temp.commit.Lock()
	c, err := tx.temp.p.PrepareCommit(tx.tv, objs)
	if err == nil {
		tx.temp.objs = objs
		err = tx.temp.p.Flush(c)
	}
	if err == nil && tx.temp.p.NeedsCheckpoint() {
		err = tx.temp.p.Checkpoint()
	}
	return tx.temp.commit.Unlock, err
}

// snapshot returns the views and the catalog of the latest commit as the
// session sees it.
func (db *DB) snapshot(ses *session) (v, tv *pager.View, cat *Catalog, release func(), err error) {
	var t *tempDB
	if ses != nil {
		t = ses.temp.Load()
	}
	if t != nil {
		t.commit.RLock()
		defer t.commit.RUnlock()
	}
	snap, err := db.p.Snapshot()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	cat = snap.Meta().(*Catalog)
	if t == nil {
		return snap.View(), nil, cat, snap.Release, nil
	}
	ts, err := t.p.Snapshot()
	if err != nil {
		snap.Release()
		return nil, nil, nil, nil, err
	}
	return snap.View(), ts.View(), t.join(cat, ts.Meta().(*schema)), func() { ts.Release(); snap.Release() }, nil
}

func (t *Table) schemaName() string {
	if t.temp {
		return "temp"
	}
	return "main"
}
