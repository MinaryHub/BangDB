package engine

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/knoxxr/bangdb/internal/btree"
	"github.com/knoxxr/bangdb/internal/pager"
	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/store"
	"github.com/knoxxr/bangdb/internal/value"
)

// metaCatalogRoot is the header meta slot holding the catalog tree root.
const metaCatalogRoot = 0

// Column describes a table column.
type Column struct {
	Name          string     `json:"name"`
	Type          value.Type `json:"type"`
	DeclType      string     `json:"decl,omitempty"`
	NotNull       bool       `json:"notNull,omitempty"`
	PrimaryKey    bool       `json:"pk,omitempty"`
	Unique        bool       `json:"unique,omitempty"`
	AutoIncrement bool       `json:"autoinc,omitempty"`
	Collate       string     `json:"collate,omitempty"` // NOCASE, RTRIM or "" (binary)
	DefaultSQL    string     `json:"default,omitempty"`
	// Generated is the expression of a generated column: its value is
	// computed from the row's other columns whenever the row is written.
	Generated string `json:"generated,omitempty"`
	// NotNullOr is the ON CONFLICT clause of NOT NULL: ROLLBACK, FAIL,
	// IGNORE, REPLACE or "" (ABORT).
	NotNullOr string `json:"notNullOr,omitempty"`

	defExpr  sql.Expr // parsed DefaultSQL
	defConst any      // value used to pad rows written before ADD COLUMN
	genFn    evalFn   // compiled Generated

	outType value.Type // derived tables: the type of the expression it comes from
}

// Table describes a table. Rows are stored in a B+tree keyed by rowid.
type Table struct {
	Name    string   `json:"name"`
	Columns []Column `json:"columns"`
	Root    uint32   `json:"root"`
	// Store names the storage kind of the rows ("" = the B+tree row
	// store; see package store).
	Store string `json:"store,omitempty"`
	// StoreOptions are the kind's options (USING kind WITH (...)).
	StoreOptions map[string]string `json:"storeOptions,omitempty"`
	RowidCol     int               `json:"rowidCol"` // INTEGER PRIMARY KEY column, or -1
	// PrimaryKey lists the primary key columns when the key is composite
	// (single-column keys are flagged on the column).
	PrimaryKey []string `json:"primaryKey,omitempty"`
	// RowidOr is the ON CONFLICT clause of an INTEGER PRIMARY KEY (that of
	// other keys is in their index).
	RowidOr string `json:"rowidOr,omitempty"`
	// Checks are CHECK constraints as SQL expressions.
	Checks      []string     `json:"checks,omitempty"`
	ForeignKeys []ForeignKey `json:"foreignKeys,omitempty"`

	kind         store.Kind // resolved Store
	storeCfg     any        // configuration of a store.ConfigurableKind
	timeCol      int        // time column of a time-keyed kind, or -1
	indexes      []*Index   // by name
	uniques      []*Index   // the unique ones in the order they are checked
	checkFns     []evalFn   // compiled Checks
	referencedBy []fkRef    // foreign keys of other tables pointing here
	keyExprs     []*keyExpr // the expressions of its expression indexes
	hasGen       bool       // it has generated columns
	keyOr        bool       // a key has an ON CONFLICT clause
	genOrder     []int      // the order to compute them in
	temp         bool       // a TEMP table (temp.go)
}

// Index is a secondary index on one or more columns. Entries are keyed by
// key(v1) || key(v2) || ... || rowid and have empty values; the value keys
// are prefix-free, so any leading subset of the columns can be searched.
type Index struct {
	Name    string   `json:"name"`
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	// Exprs is empty, or has an entry per key part: the SQL of a part that
	// is an expression (Columns then holds the same text), "" for a column.
	Exprs []string `json:"exprs,omitempty"`
	// Colls is empty, or has the COLLATE of each key part ("": that of the
	// column).
	Colls  []string `json:"colls,omitempty"`
	Column string   `json:"column,omitempty"` // legacy single-column form
	Unique bool     `json:"unique,omitempty"`
	Auto   bool     `json:"auto,omitempty"` // created for UNIQUE / PRIMARY KEY
	Or     string   `json:"or,omitempty"`   // the constraint's ON CONFLICT clause; "" is ABORT
	// Seq numbers the indexes of the table in the order they were made. It
	// is 0 for the indexes of older versions.
	Seq  int    `json:"seq,omitempty"`
	Root uint32 `json:"root"`
	// Stats (from ANALYZE): Stats[k] is the average number of entries
	// sharing the values of the first k+1 indexed columns.
	Stats []float64 `json:"stats,omitempty"`
	// Where makes a partial index: only rows for which it is true have
	// entries.
	Where string `json:"where,omitempty"`
	// Sem is the version of the evaluation rules that the entries of an
	// expression or partial index were computed with (see reindex.go).
	Sem int `json:"sem,omitempty"`

	stale bool   // the entries follow older rules: not usable
	pred  evalFn // compiled Where
	defs  []any  // the table's column defaults, for rows shorter than it
	table *Table
	cols  []int        // per key part: column position, or the pseudo column of an expression
	exprs []*keyExpr   // per key part: its expression, or nil for a column
	types []value.Type // per key part: the type its values are keyed as
	colls []string     // collation per column: keys of collated text are folded
	kind  store.Kind   // the table's storage kind, which also stores its indexes
	temp  bool         // the index of a TEMP table
}

// key returns the index key part for row (without the rowid), truncated if
// it is long (see truncKey).
func (ix *Index) key(row []any) []byte {
	k, _ := truncKey(ix.fullKey(row))
	return k
}

// fullKey is the untruncated key part for row.
func (ix *Index) fullKey(row []any) []byte {
	var k []byte
	for i := range ix.cols {
		k = value.AppendKey(k, foldValue(ix.value(i, row), ix.colls[i]))
	}
	return k
}

// keyLimit is the longest index key part stored as is. A longer key part is
// stored as its first keyLimit bytes, a 0x00 byte and an 8-byte hash of the
// whole part; a stored part longer than keyLimit marks such a key.
//
// Keys sharing their first keyLimit bytes form a group: groups keep the
// order of the values (the cut is monotonic) and are contiguous, but inside
// a group entries are ordered by hash. So an equality search on the whole
// key finds its entries by hash (and compares the rows' values, as hashes
// can collide), a search on part of the key or a range uses the group
// prefix (groupKey) and lets the level's filters recheck, and ordered scans
// sort each group by value (keyOrder).
const keyLimit = btree.MaxKey - 8 - 9

// truncKey returns the stored form of a whole key part.
func truncKey(k []byte) ([]byte, bool) {
	if len(k) <= keyLimit {
		return k, false
	}
	h := fnv.New64a()
	h.Write(k)
	return h.Sum(append(k[:keyLimit:keyLimit], 0)), true
}

// groupKey returns the search prefix for a partial key or a range bound: a
// cut key stands for its whole group.
func groupKey(k []byte) ([]byte, bool) {
	if len(k) <= keyLimit {
		return k, false
	}
	return append(k[:keyLimit:keyLimit], 0), true
}

func isTruncated(part []byte) bool { return len(part) > keyLimit }

// truncGroup returns the group prefix of a stored (truncated) key part.
func truncGroup(part []byte) []byte { return part[:keyLimit+1] }

// hasNull reports whether any indexed value of row is NULL (such rows never
// conflict in a UNIQUE index).
func (ix *Index) hasNull(row []any) bool {
	for i := range ix.cols {
		if ix.value(i, row) == nil {
			return true
		}
	}
	return false
}

func (ix *Index) columnList() string { return ix.keyPartList() }

func quoteIdents(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = sql.QuoteIdent(n)
	}
	return strings.Join(q, ", ")
}

// spec describes t to its storage kind.
func (t *Table) spec() store.TableSpec {
	s := store.TableSpec{RowidColumn: t.RowidCol, Options: t.StoreOptions}
	for _, c := range t.Columns {
		s.Columns = append(s.Columns, store.ColumnSpec{Name: c.Name, Type: string(c.Type), NotNull: c.NotNull})
	}
	return s
}

// configure validates t for its storage kind (after it was created or its
// columns changed) and keeps the kind's configuration.
func (t *Table) configure() error {
	t.storeCfg, t.timeCol = nil, -1
	ck, ok := t.kind.(store.ConfigurableKind)
	if !ok {
		if t.kind.Volatile() {
			return checkVolatileOptions(t)
		}
		if len(t.StoreOptions) > 0 {
			return fmt.Errorf("bangdb: storage kind %s takes no options", kindName(t.Store))
		}
		return nil
	}
	cfg, err := ck.Configure(t.spec())
	if err != nil {
		return err
	}
	t.storeCfg = cfg
	// The time column is part of the configuration: no view is needed.
	if tk, ok := ck.OpenConfigured(nil, 0, cfg).(store.TimeKeyer); ok {
		t.timeCol = tk.TimeColumn()
	}
	return nil
}

func kindName(s string) string {
	if s == "" {
		return "btree"
	}
	return s
}

// ColIndex returns the column position by name (case-insensitive), or -1.
func (t *Table) ColIndex(name string) int {
	for i, c := range t.Columns {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

// Catalog is the in-memory schema. A committed catalog is immutable; write
// transactions clone it before applying DDL.
type Catalog struct {
	*schema          // the objects of the database
	temp    *schema  // the TEMP objects of the session (see temp.go), or nil
	plain   *Catalog // the catalog without them if there are any
}

// schema holds objects by their name in lower case. They know from temp where
// they belong.
type schema struct {
	temp     bool
	tables   map[string]*Table
	indexes  map[string]*Index
	views    map[string]*View
	triggers map[string]*Trigger
	closures map[string]*Closure
}

func newSchema(temp bool) *schema {
	return &schema{temp: temp, tables: map[string]*Table{}, indexes: map[string]*Index{}, views: map[string]*View{},
		triggers: map[string]*Trigger{}, closures: map[string]*Closure{}}
}

func newCatalog() *Catalog { return &Catalog{schema: newSchema(false)} }

// ForeignKey makes Columns of a table refer to RefColumns (a primary key or
// UNIQUE constraint) of RefTable.
type ForeignKey struct {
	Columns    []string `json:"columns"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
	OnDelete   string   `json:"onDelete,omitempty"` // "", NO ACTION, RESTRICT, CASCADE, SET NULL, SET DEFAULT
	OnUpdate   string   `json:"onUpdate,omitempty"`
	Deferred   bool     `json:"deferred,omitempty"` // checked at COMMIT

	cols []int
}

type fkRef struct {
	child *Table
	fk    *ForeignKey
}

// View is a named SELECT.
type View struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns,omitempty"`
	SQL     string   `json:"sql"`

	sel  *sql.Select
	temp bool
}

func (c *schema) view(name string) *View { return c.views[strings.ToLower(name)] }

// ViewNames returns the names of the views, without TEMP views.
func (c *schema) ViewNames() []string {
	var out []string
	for _, v := range c.views {
		out = append(out, v.Name)
	}
	return out
}

func viewKey(name string) []byte { return []byte("v\x00" + strings.ToLower(name)) }

func (v *View) prepare() error {
	stmts, _, err := sql.Parse(v.SQL)
	if err != nil {
		return fmt.Errorf("bangdb: view %s: %w", v.Name, err)
	}
	sel, ok := stmts[0].(*sql.Select)
	if len(stmts) != 1 || !ok {
		return fmt.Errorf("bangdb: view %s is not a single SELECT", v.Name)
	}
	v.sel = sel
	return nil
}

func (c *schema) table(name string) *Table { return c.tables[strings.ToLower(name)] }
func (c *schema) index(name string) *Index { return c.indexes[strings.ToLower(name)] }

// Table returns the table called name (case-insensitive), or nil. The
// table must not be modified. TEMP tables are not found.
func (c *schema) Table(name string) *Table { return c.table(name) }

// Indexes returns the table's indexes, including those created for UNIQUE
// and PRIMARY KEY constraints.
func (t *Table) Indexes() []*Index { return append([]*Index(nil), t.indexes...) }

// TableNames returns the names of the tables, without TEMP tables.
func (c *schema) TableNames() []string {
	var out []string
	for _, t := range c.tables {
		out = append(out, t.Name)
	}
	return out
}

func (c *schema) clone() *schema {
	n := newSchema(c.temp)
	for k, t := range c.tables {
		nt := *t
		nt.Columns = append([]Column(nil), t.Columns...)
		nt.PrimaryKey = append([]string(nil), t.PrimaryKey...)
		if t.StoreOptions != nil {
			nt.StoreOptions = map[string]string{}
			for k, v := range t.StoreOptions {
				nt.StoreOptions[k] = v
			}
		}
		nt.Checks = append([]string(nil), t.Checks...)
		nt.ForeignKeys = nil
		for _, fk := range t.ForeignKeys {
			fk.Columns = append([]string(nil), fk.Columns...)
			fk.RefColumns = append([]string(nil), fk.RefColumns...)
			fk.cols = nil
			nt.ForeignKeys = append(nt.ForeignKeys, fk)
		}
		nt.indexes, nt.uniques, nt.checkFns, nt.referencedBy, nt.keyExprs = nil, nil, nil, nil, nil
		n.tables[k] = &nt
	}
	for k, tr := range c.triggers {
		n.triggers[k] = tr // immutable once created
	}
	for k, cl := range c.closures {
		n.closures[k] = cl // replaced, never modified
	}
	for k, v := range c.views {
		nv := *v
		n.views[k] = &nv
	}
	for k, ix := range c.indexes {
		ni := *ix
		ni.Columns = append([]string(nil), ix.Columns...)
		ni.Exprs = append([]string(nil), ix.Exprs...)
		ni.Colls = append([]string(nil), ix.Colls...)
		ni.cols, ni.colls, ni.exprs, ni.types, ni.table = nil, nil, nil, nil, nil
		n.indexes[k] = &ni
	}
	n.link()
	return n
}

// link rebuilds the derived table->index pointers.
func (c *schema) link() {
	for _, t := range c.tables {
		t.indexes = t.indexes[:0]
		t.referencedBy = t.referencedBy[:0]
		t.keyExprs = nil
		t.keyOr = t.RowidOr != ""
		t.compileGenerated()
	}
	for _, t := range c.tables {
		for i := range t.ForeignKeys {
			fk := &t.ForeignKeys[i]
			fk.cols = fk.cols[:0]
			for _, name := range fk.Columns {
				fk.cols = append(fk.cols, t.ColIndex(name))
			}
			if p := c.table(fk.RefTable); p != nil {
				p.referencedBy = append(p.referencedBy, fkRef{t, fk})
			}
		}
		t.compileChecks()
	}
	for _, ix := range c.indexes {
		t := c.table(ix.Table)
		if t == nil {
			continue
		}
		ix.resolve(t)
		t.indexes = append(t.indexes, ix)
		t.keyOr = t.keyOr || ix.Or != ""
	}
	for _, t := range c.tables { // not in the random order of the maps
		slices.SortFunc(t.indexes, func(a, b *Index) int { return strings.Compare(a.Name, b.Name) })
		// As in SQLite the newest is checked first. That decides what
		// happens to a row that violates keys with different conflict
		// handling.
		t.uniques = slices.DeleteFunc(t.bySeq(), func(ix *Index) bool { return !ix.Unique })
		slices.Reverse(t.uniques)
		// The actions of a table's foreign keys run from the last to the
		// first, as in SQLite.
		slices.SortFunc(t.referencedBy, func(a, b fkRef) int {
			if n := strings.Compare(a.child.Name, b.child.Name); n != 0 {
				return n
			}
			return b.child.fkIndex(b.fk) - a.child.fkIndex(a.fk)
		})
	}
}

func (ix *Index) resolve(t *Table) {
	if len(ix.Columns) == 0 && ix.Column != "" {
		ix.Columns, ix.Column = []string{ix.Column}, ""
	}
	ix.kind = t.kind
	ix.defs, ix.pred = nil, nil
	if ix.Where != "" {
		for _, c := range t.Columns {
			ix.defs = append(ix.defs, c.defConst)
		}
		f, err := compileCheck(t, ix.Where)
		if err != nil {
			err := fmt.Errorf("bangdb: WHERE of index %s: %w", ix.Name, err)
			f = func(*env) (any, error) { return nil, err }
		}
		ix.pred = f
	}
	ix.table = t
	ix.cols, ix.colls, ix.exprs, ix.types = ix.cols[:0], ix.colls[:0], ix.exprs[:0], ix.types[:0]
	for k, c := range ix.Columns {
		if k < len(ix.Exprs) && ix.Exprs[k] != "" {
			ke, id := t.keyExpr(ix.Exprs[k])
			ix.cols, ix.colls = append(ix.cols, id), append(ix.colls, "")
			ix.exprs, ix.types = append(ix.exprs, ke), append(ix.types, ke.typ)
			ix.collate(k)
			continue
		}
		i := t.ColIndex(c)
		ix.cols = append(ix.cols, i)
		coll, typ := "", value.Any
		if i >= 0 {
			coll, typ = t.Columns[i].Collate, t.Columns[i].Type
		}
		ix.colls = append(ix.colls, coll)
		ix.exprs, ix.types = append(ix.exprs, nil), append(ix.types, typ)
		ix.collate(k)
	}
	ix.checkRules(t)
}

// collate applies the COLLATE of key part k.
func (ix *Index) collate(k int) {
	if k < len(ix.Colls) && ix.Colls[k] != "" {
		ix.colls[k] = indexCollation(ix.Colls[k])
	}
}

func tableKey(name string) []byte { return []byte("t\x00" + strings.ToLower(name)) }
func indexKey(name string) []byte { return []byte("i\x00" + strings.ToLower(name)) }

func loadCatalog(v *pager.View) (*Catalog, error) {
	c := newCatalog()
	root := v.Meta(metaCatalogRoot)
	if root == 0 {
		return c, nil
	}
	tr := btree.Open(v, root)
	cur := tr.Seek(nil)
	for ; cur.Valid(); cur.Next() {
		k := cur.Key()
		data, err := cur.Value()
		if err != nil {
			return nil, err
		}
		switch k[0] {
		case 't':
			t := &Table{}
			if err := json.Unmarshal(data, t); err != nil {
				return nil, fmt.Errorf("bangdb: corrupt catalog entry %q: %w", k, err)
			}
			for i := range t.Columns {
				if err := t.Columns[i].prepareDefault(); err != nil {
					return nil, err
				}
			}
			kind, err := store.Lookup(t.Store)
			if err != nil {
				return nil, fmt.Errorf("table %s: %w", t.Name, err)
			}
			t.kind = kind
			if err := t.configure(); err != nil {
				return nil, fmt.Errorf("table %s: %w", t.Name, err)
			}
			c.tables[strings.ToLower(t.Name)] = t
		case 'i':
			ix := &Index{}
			if err := json.Unmarshal(data, ix); err != nil {
				return nil, fmt.Errorf("bangdb: corrupt catalog entry %q: %w", k, err)
			}
			c.indexes[strings.ToLower(ix.Name)] = ix
		case 'v':
			v := &View{}
			if err := json.Unmarshal(data, v); err != nil {
				return nil, fmt.Errorf("bangdb: corrupt catalog entry %q: %w", k, err)
			}
			if err := v.prepare(); err != nil {
				return nil, err
			}
			c.views[strings.ToLower(v.Name)] = v
		case 'g':
			tr := &Trigger{}
			if err := json.Unmarshal(data, tr); err != nil {
				return nil, fmt.Errorf("bangdb: corrupt catalog entry %q: %w", k, err)
			}
			if err := tr.prepare(); err != nil {
				return nil, err
			}
			c.triggers[strings.ToLower(tr.Name)] = tr
		case 'h':
			cl := &Closure{}
			if err := json.Unmarshal(data, cl); err != nil {
				return nil, fmt.Errorf("bangdb: corrupt catalog entry %q: %w", k, err)
			}
			c.closures[strings.ToLower(cl.Name)] = cl
		}
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	c.link()
	return c, nil
}

func (col *Column) prepareDefault() error {
	col.defExpr, col.defConst = nil, nil
	if col.DefaultSQL == "" {
		return nil
	}
	e, err := sql.ParseExpr(col.DefaultSQL)
	if err != nil {
		return fmt.Errorf("bangdb: bad default for column %s: %w", col.Name, err)
	}
	col.defExpr = e
	if v, ok := constValue(e); ok {
		if v, err = value.Coerce(v, col.Type); err == nil {
			col.defConst = v
		}
	}
	return nil
}

// constValue evaluates literal-only expressions such as 1, -2.5 or 'x'.
func constValue(e sql.Expr) (any, bool) {
	switch x := e.(type) {
	case *sql.Literal:
		return x.Value, true
	case *sql.Unary:
		v, ok := constValue(x.X)
		if !ok || x.Op != "-" {
			return nil, false
		}
		switch n := v.(type) {
		case int64:
			return -n, true
		case float64:
			return -n, true
		}
	}
	return nil, false
}

func catalogTree(v *pager.View) (*btree.Tree, error) {
	root := v.Meta(metaCatalogRoot)
	if root == 0 {
		var err error
		if root, err = btree.Create(v); err != nil {
			return nil, err
		}
		v.SetMeta(metaCatalogRoot, root)
	}
	return btree.Open(v, root), nil
}

func saveEntry(v *pager.View, key []byte, obj any) error {
	tr, err := catalogTree(v)
	if err != nil {
		return err
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return tr.Put(key, data)
}

func deleteEntry(v *pager.View, key []byte) error {
	tr, err := catalogTree(v)
	if err != nil {
		return err
	}
	_, err = tr.Delete(key)
	return err
}

// Describe renders a table (and its user-created indexes) as SQL.
func (c *schema) Describe(name string) string {
	t := c.table(name)
	if t == nil {
		return ""
	}
	out := t.createSQL()
	for _, ix := range t.bySeq() {
		if !ix.Auto {
			out += "\n" + ix.createSQL()
		}
	}
	return out
}

// bySeq returns t's indexes in the order they were made.
func (t *Table) bySeq() []*Index {
	out := slices.Clone(t.indexes)
	slices.SortStableFunc(out, func(a, b *Index) int { return a.Seq - b.Seq })
	return out
}

// createSQL is the CREATE TABLE statement of t (without its own indexes).
func (t *Table) createSQL() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "CREATE TABLE %s (\n", sql.QuoteIdent(t.Name))
	conflict := func(or string) string {
		if or == "" {
			return ""
		}
		return " ON CONFLICT " + or
	}
	keyConflict := func(cols ...string) string {
		for _, ix := range t.indexes {
			if ix.Auto && sameNames(ix.Columns, cols) {
				return conflict(ix.Or)
			}
		}
		return ""
	}
	for i, col := range t.Columns {
		fmt.Fprintf(&sb, "  %s", sql.QuoteIdent(col.Name))
		if col.DeclType != "" {
			sb.WriteString(" " + col.DeclType)
		}
		if col.PrimaryKey && len(t.PrimaryKey) == 0 {
			sb.WriteString(" PRIMARY KEY")
			if i == t.RowidCol {
				sb.WriteString(conflict(t.RowidOr))
			} else {
				sb.WriteString(keyConflict(col.Name))
			}
		}
		if col.AutoIncrement {
			sb.WriteString(" AUTOINCREMENT")
		}
		if col.NotNull {
			sb.WriteString(" NOT NULL" + conflict(col.NotNullOr))
		}
		if col.Unique {
			sb.WriteString(" UNIQUE" + keyConflict(col.Name))
		}
		if col.Generated != "" {
			sb.WriteString(" GENERATED ALWAYS AS (" + col.Generated + ") STORED")
		}
		if col.DefaultSQL != "" {
			sb.WriteString(" DEFAULT " + col.DefaultSQL)
		}
		if col.Collate != "" {
			sb.WriteString(" COLLATE " + col.Collate)
		}
		if i < len(t.Columns)-1 {
			sb.WriteString(",")
		}
		sb.WriteString("\n")
	}
	var constraints []string
	pk := "PRIMARY KEY (" + quoteIdents(t.PrimaryKey) + ")" + keyConflict(t.PrimaryKey...)
	for _, ix := range t.bySeq() {
		if ix.Auto && len(t.PrimaryKey) > 0 && sameNames(ix.Columns, t.PrimaryKey) {
			constraints = append(constraints, pk)
		} else if ix.Auto && !slices.ContainsFunc(t.keys(), func(k []string) bool { return sameNames(k, ix.Columns) }) {
			constraints = append(constraints, "UNIQUE ("+ix.columnList()+")"+conflict(ix.Or))
		}
	}
	if len(t.PrimaryKey) > 0 && !slices.Contains(constraints, pk) { // see lostKeys
		constraints = append(constraints, pk)
	}
	for _, chk := range t.Checks {
		constraints = append(constraints, "CHECK ("+chk+")")
	}
	for _, fk := range t.ForeignKeys {
		s := fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s", quoteIdents(fk.Columns), sql.QuoteIdent(fk.RefTable))
		if len(fk.RefColumns) > 0 { // else the primary key of a table not yet created
			s += " (" + quoteIdents(fk.RefColumns) + ")"
		}
		if fk.OnDelete != "" {
			s += " ON DELETE " + fk.OnDelete
		}
		if fk.OnUpdate != "" {
			s += " ON UPDATE " + fk.OnUpdate
		}
		if fk.Deferred {
			s += " DEFERRABLE INITIALLY DEFERRED"
		}
		constraints = append(constraints, s)
	}
	if len(constraints) > 0 {
		out := strings.TrimSuffix(sb.String(), "\n")
		sb.Reset()
		sb.WriteString(out + ",\n  " + strings.Join(constraints, ",\n  ") + "\n")
	}
	sb.WriteString(")")
	if t.Store != "" {
		sb.WriteString(" USING " + t.Store)
	}
	if len(t.StoreOptions) > 0 {
		var opts []string
		for k, v := range t.StoreOptions {
			if _, err := strconv.ParseFloat(v, 64); err != nil && !isIdent(v) {
				v = "'" + strings.ReplaceAll(v, "'", "''") + "'"
			}
			opts = append(opts, k+" = "+v)
		}
		sort.Strings(opts)
		sb.WriteString(" WITH (" + strings.Join(opts, ", ") + ")")
	}
	sb.WriteString(";")
	return sb.String()
}

// createSQL is the CREATE INDEX statement of ix.
func (ix *Index) createSQL() string {
	u := ""
	if ix.Unique {
		u = "UNIQUE "
	}
	where := ""
	if ix.Where != "" {
		where = " WHERE " + ix.Where
	}
	return fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)%s;", u, sql.QuoteIdent(ix.Name), sql.QuoteIdent(ix.Table), ix.columnList(), where)
}

func isIdent(s string) bool {
	for i, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return s != ""
}
