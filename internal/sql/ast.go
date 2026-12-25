// Package sql contains the SQL lexer, AST and recursive-descent parser.
package sql

// Stmt is any parsed statement.
type Stmt interface{ stmt() }

// Expr is any expression node.
type Expr interface{ expr() }

type ColumnDef struct {
	Name          string
	Type          string
	PrimaryKey    bool
	AutoIncrement bool
	NotNull       bool
	Unique        bool
	// PrimaryKeyOr, NotNullOr and UniqueOr are the ON CONFLICT clauses of
	// these constraints (ROLLBACK, ABORT, FAIL, IGNORE, REPLACE), or "".
	PrimaryKeyOr, NotNullOr, UniqueOr string

	Default    Expr   // nil = no default
	Collate    string // NOCASE, RTRIM, BINARY or ""
	Check      Expr   // column CHECK constraint
	References *ForeignKey
	// Generated is the expression of a generated column:
	// [GENERATED ALWAYS] AS (expr) [STORED | VIRTUAL].
	Generated Expr
}

// ForeignKey is FOREIGN KEY (cols) REFERENCES table [(cols)] [actions], or
// the column form "REFERENCES table [(col)]".
type ForeignKey struct {
	Columns    []string // empty for the column form
	RefTable   string
	RefColumns []string // empty: the referenced table's primary key
	OnDelete   string   // NO ACTION (default), RESTRICT, CASCADE, SET NULL, SET DEFAULT
	OnUpdate   string
	// Deferred is DEFERRABLE INITIALLY DEFERRED: checked at COMMIT.
	Deferred bool
}

// Names of tables, views, indexes and triggers may be qualified with a schema:
// Schema is "main" (the database), "temp" (the TEMP objects of the session) or
// "" (temp goes before main). Temp marks CREATE TEMP.

type CreateTable struct {
	Name        string
	Schema      string
	Temp        bool
	IfNotExists bool
	Columns     []ColumnDef
	PrimaryKey  []string   // table constraint PRIMARY KEY (a, b, ...)
	Uniques     [][]string // table constraints UNIQUE (a, b, ...)
	// PrimaryKeyAt is the number of Uniques before the PRIMARY KEY.
	PrimaryKeyAt int
	// PrimaryKeyOr and UniquesOr are their ON CONFLICT clauses, or "".
	PrimaryKeyOr string
	UniquesOr    []string
	Checks       []Expr // table constraints CHECK (...)
	ForeignKeys  []ForeignKey
	Using        string // storage kind (CREATE TABLE ... USING kind); "" = default
	// UsingOptions are the kind's options: USING kind WITH (name = value).
	UsingOptions map[string]string
	// As is the query of CREATE TABLE ... AS SELECT: it gives the columns
	// and the rows (Columns and the constraints are then empty).
	As *Select
}

type CreateView struct {
	Name        string
	Schema      string
	Temp        bool
	IfNotExists bool
	OrReplace   bool
	Columns     []string // optional column names
	Select      *Select
	SQL         string // the SELECT's original text
}

// CreateTrigger is CREATE TRIGGER name {BEFORE|AFTER|INSTEAD OF}
// {INSERT|DELETE|UPDATE [OF cols]} ON table [FOR EACH ROW] [WHEN expr]
// BEGIN stmts END.
type CreateTrigger struct {
	Name        string
	Schema      string
	Temp        bool
	IfNotExists bool
	Timing      string   // BEFORE, AFTER or INSTEAD OF (views)
	Event       string   // INSERT, UPDATE or DELETE
	Columns     []string // UPDATE OF columns
	Table       string
	TableSchema string
	When        Expr
	Body        []Stmt // INSERT, UPDATE, DELETE or SELECT statements
	// TablePos is the position of the table's name in SQL.
	TablePos int
	SQL      string // the whole statement's text
}

type DropTrigger struct {
	Name     string
	Schema   string
	IfExists bool
}

// CreateClosure is CREATE CLOSURE [IF NOT EXISTS] name ON table (child,
// parent): a table called name whose rows (anc, des, depth) are kept equal
// to the transitive closure of the child -> parent edges of table.
type CreateClosure struct {
	Name        string
	IfNotExists bool
	Table       string
	Child       string
	Parent      string
}

type DropClosure struct {
	Name     string
	IfExists bool
}

type DropView struct {
	Name     string
	Schema   string
	IfExists bool
}

type DropTable struct {
	Name     string
	Schema   string
	IfExists bool
}

type AlterTableAddColumn struct {
	Table  string
	Schema string
	Column ColumnDef
}

type AlterTableRename struct {
	Table   string
	Schema  string
	NewName string
}

type AlterTableRenameColumn struct {
	Table    string
	Schema   string
	Old, New string
}

type AlterTableDropColumn struct {
	Table  string
	Schema string
	Column string
}

// AlterTableAlterColumn is ALTER TABLE t ALTER [COLUMN] c action.
type AlterTableAlterColumn struct {
	Table  string
	Schema string
	Column string
	Action string // SET NOT NULL, DROP NOT NULL, SET DEFAULT, DROP DEFAULT
	Value  Expr   // SET DEFAULT
}

type CreateIndex struct {
	Name        string
	Schema      string
	Table       string
	TableSchema string
	Columns     []string
	// Exprs is nil, or has an entry per key part: the expression of a part
	// that is not a plain column (whose Columns entry is then ""), else nil.
	Exprs       []Expr
	Unique      bool
	IfNotExists bool
	Where       Expr // partial index condition, or nil
}

type DropIndex struct {
	Name     string
	Schema   string
	IfExists bool
}

// With is a WITH clause: common table expressions visible to the statement
// it precedes.
type With struct {
	Recursive bool // WITH RECURSIVE: a CTE may refer to itself
	CTEs      []CTE
}

// CTE is one "name [(columns)] AS (select)" of a WITH clause.
type CTE struct {
	Name    string
	Columns []string // optional column names
	Select  *Select
}

type Insert struct {
	With    *With
	Table   string
	Schema  string
	Alias   string // INSERT INTO t AS alias (used by ON CONFLICT DO UPDATE)
	Columns []string
	Rows    [][]Expr // VALUES rows, or
	Select  *Select  // INSERT ... SELECT, or
	// DefaultValues is INSERT INTO t DEFAULT VALUES: one row of defaults.
	DefaultValues bool
	Or            string // "", "IGNORE" or "REPLACE" (INSERT OR ...)
	OnConflict    *OnConflict
	Returning     []SelectItem
}

// OnConflict is the UPSERT clause:
// ON CONFLICT [(cols) [WHERE cond]] DO NOTHING | DO UPDATE SET ... [WHERE ...].
type OnConflict struct {
	Target []string // empty: any uniqueness conflict
	// TargetExprs is nil, or has an entry per target part as in
	// CreateIndex.Exprs: the expression of a part that is not a column.
	TargetExprs []Expr
	TargetWhere Expr // condition of the partial unique index that is meant
	DoNothing   bool
	Sets        []Assignment
	Where       Expr
	Next        *OnConflict // a further ON CONFLICT clause, tried in order
}

type TableRef struct {
	Name   string
	Schema string
	Alias  string
	Sub    *Select // derived table: FROM (SELECT ...) AS alias
	// Lateral allows Sub to use the columns of the tables to its left.
	Lateral bool
	// Base marks a name that must be a stored table (the target of UPDATE
	// or DELETE), never a common table expression.
	Base bool
	// Func marks a table-valued function call, FROM name(args): its rows
	// are computed from Args, which may use the tables to its left.
	Func bool
	Args []Expr
	// Columns renames the columns: ... AS alias (c1, c2).
	Columns []string
	// Nest marks a parenthesised join, FROM a LEFT JOIN (b JOIN c ON ...)
	// ON ...: Sub is SELECT * FROM b JOIN c ..., whose columns keep their
	// own table names.
	Nest bool
	// Index is the index of INDEXED BY; NotIndexed is NOT INDEXED.
	Index      string
	NotIndexed bool
}

// Join is one step of a FROM clause. Left and Right together are FULL.
type Join struct {
	Left    bool // LEFT or FULL [OUTER] JOIN: keep unmatched rows of the left side
	Right   bool // RIGHT or FULL [OUTER] JOIN: keep unmatched rows of Table
	Table   TableRef
	On      Expr     // nil for CROSS JOIN / comma join
	Using   []string // JOIN ... USING (c1, c2)
	Natural bool     // NATURAL JOIN: USING every common column
}

type SelectItem struct {
	Expr      Expr
	Alias     string
	Star      bool   // * or t.*
	StarTable string // t in t.*
}

type OrderItem struct {
	Expr Expr
	Desc bool
	// NullsFlip puts NULLs at the other end than usual. They count as the
	// smallest value, so it is set by ASC NULLS LAST and DESC NULLS FIRST.
	NullsFlip bool
}

type Select struct {
	With     *With // WITH clause in front of the SELECT
	Distinct bool
	Items    []SelectItem
	From     *TableRef
	Joins    []Join
	Where    Expr
	GroupBy  []Expr
	// GroupSets is not nil for ROLLUP, CUBE and GROUPING SETS: the terms of
	// GroupBy (by position) of each grouping.
	GroupSets [][]int
	Having    Expr
	// Compound holds further SELECTs combined with UNION [ALL] / INTERSECT /
	// EXCEPT. When present, OrderBy/Limit/Offset apply to the combined result.
	Compound []SetOp
	OrderBy  []OrderItem
	Limit    Expr
	Offset   Expr
}

// SetOp is one "UNION [ALL] | INTERSECT | EXCEPT <select>" step.
type SetOp struct {
	Op     string // "UNION", "UNION ALL", "INTERSECT", "EXCEPT"
	Select *Select
}

type Assignment struct {
	Column string
	Value  Expr
}

type Update struct {
	With      *With
	Or        string // "", "IGNORE" or "REPLACE" (UPDATE OR ...)
	Table     string
	Schema    string
	Alias     string
	Sets      []Assignment
	From      *TableRef // UPDATE ... FROM
	Joins     []Join    // further tables of FROM
	Where     Expr
	Returning []SelectItem
	OrderBy   []OrderItem // UPDATE ... ORDER BY ... LIMIT
	Limit     Expr
	Offset    Expr
}

type Delete struct {
	With      *With
	Table     string
	Schema    string
	Alias     string
	Where     Expr
	Returning []SelectItem
	OrderBy   []OrderItem // DELETE ... ORDER BY ... LIMIT
	Limit     Expr
	Offset    Expr
}

type Begin struct{}

// Savepoint is SAVEPOINT name.
type Savepoint struct{ Name string }

// Release is RELEASE [SAVEPOINT] name.
type Release struct{ Name string }

// Reindex is REINDEX [table | index]: rebuilds indexes from the rows.
type Reindex struct{ Schema, Name string }

// Vacuum rebuilds the database file compactly, or with Into (VACUUM INTO
// path) writes the compact copy to another file.
type Vacuum struct{ Into Expr }

// Pragma reads (Value == nil) or sets a database setting:
// PRAGMA name, PRAGMA name = value, PRAGMA name(value).
type Pragma struct {
	Name   string // lower case
	Schema string
	Value  Expr
	// Call is set for the function form, whose argument is an operand
	// (PRAGMA table_info(users)), not a new value.
	Call bool
}

// Analyze collects index statistics for the query planner (all tables,
// or one).
type Analyze struct{ Schema, Table string }
type Commit struct{}

// Rollback is ROLLBACK, or ROLLBACK TO [SAVEPOINT] To.
type Rollback struct{ To string }

// Explain wraps a statement whose query plan should be shown.
type Explain struct {
	Stmt    Stmt
	Analyze bool // EXPLAIN ANALYZE: run the statement and report actual row counts
}

func (*CreateTable) stmt()            {}
func (*DropTable) stmt()              {}
func (*AlterTableAddColumn) stmt()    {}
func (*AlterTableRename) stmt()       {}
func (*AlterTableRenameColumn) stmt() {}
func (*AlterTableDropColumn) stmt()   {}
func (*CreateIndex) stmt()            {}
func (*DropIndex) stmt()              {}
func (*CreateView) stmt()             {}
func (*DropView) stmt()               {}
func (*Insert) stmt()                 {}
func (*Select) stmt()                 {}
func (*Update) stmt()                 {}
func (*Delete) stmt()                 {}
func (*Begin) stmt()                  {}
func (*Vacuum) stmt()                 {}
func (*Analyze) stmt()                {}
func (*Pragma) stmt()                 {}
func (*Commit) stmt()                 {}
func (*Rollback) stmt()               {}
func (*Explain) stmt()                {}
func (*CreateTrigger) stmt()          {}
func (*DropTrigger) stmt()            {}
func (*CreateClosure) stmt()          {}
func (*DropClosure) stmt()            {}
func (*AlterTableAlterColumn) stmt()  {}
func (*Savepoint) stmt()              {}
func (*Release) stmt()                {}
func (*Reindex) stmt()                {}

// ---- Expressions ----

type Literal struct{ Value any }

// Param is a placeholder; Index is the 0-based argument slot. Named
// placeholders (:name, @name, $name) share a slot per name.
type Param struct {
	Index int
	Name  string
}

type ColumnRef struct {
	Table string // optional qualifier
	Name  string
}

type Unary struct {
	Op string // "-", "~", "NOT"
	X  Expr
}

type Binary struct {
	// Op is one of + - * / % || -> ->> & | << >> = != < <= > >= AND OR, or
	// IS and IS NOT, the comparisons that treat NULL as a value.
	Op   string
	L, R Expr
}

// Row is a row value (a, b, ...), usable in comparisons, IN and UPDATE SET.
type Row struct{ Items []Expr }

// IsTrue is x IS [NOT] TRUE and x IS [NOT] FALSE.
type IsTrue struct {
	X    Expr
	Want bool // TRUE or FALSE
	Not  bool
}

type IsNull struct {
	X   Expr
	Not bool
}

type In struct {
	X    Expr
	List []Expr
	Sub  *Select // x IN (SELECT ...)
	Not  bool
	// Op makes it x Op ANY (SELECT ...), or with All x Op ALL (SELECT ...).
	// "= ANY" and "!= ALL" are IN and NOT IN.
	Op  string
	All bool
}

// Collate is "x COLLATE name".
type Collate struct {
	X    Expr
	Name string
}

// Subquery is a scalar subquery: (SELECT ...).
type Subquery struct {
	Select *Select
	// Cols > 0 makes it column Col of a subquery that returns Cols columns:
	// a part of a row value, as in (a, b) = (SELECT x, y ...).
	Cols, Col int
}

// Exists is [NOT] EXISTS (SELECT ...).
type Exists struct {
	Select *Select
	Not    bool
}

type Between struct {
	X, Lo, Hi Expr
	Not       bool
}

// Like is x [NOT] LIKE|GLOB|REGEXP pattern [ESCAPE c].
type Like struct {
	Op         string // LIKE, GLOB or REGEXP
	X, Pattern Expr
	Escape     Expr // nil without ESCAPE
	Not        bool
}

type Func struct {
	Name     string // upper-case
	Args     []Expr
	Star     bool // COUNT(*)
	Distinct bool
	OrderBy  []OrderItem // aggregate(... ORDER BY ...)
	Filter   Expr        // aggregate(...) FILTER (WHERE ...)
	Over     *Window     // window function call: f(...) OVER (...)
}

// Window is the OVER clause of a window function. Named windows (the WINDOW
// clause) are resolved by the parser.
type Window struct {
	PartitionBy []Expr
	OrderBy     []OrderItem
	Frame       *Frame // nil: the default frame

	name, base string // OVER name, OVER (base ...), until resolved
}

// Frame is ROWS|RANGE|GROUPS BETWEEN Start AND End [EXCLUDE ...].
type Frame struct {
	Rows       bool // ROWS
	Groups     bool // GROUPS; neither: RANGE
	Start, End FrameBound
	Exclude    string // "", "CURRENT ROW", "GROUP" or "TIES"
}

// Frame bound kinds.
const (
	UnboundedPreceding = iota
	Preceding
	CurrentRow
	Following
	UnboundedFollowing
)

// FrameBound is one end of a frame; N is the offset of Preceding/Following.
type FrameBound struct {
	Kind int
	N    Expr
}

type Case struct {
	Operand Expr // optional: CASE x WHEN ...
	Whens   []When
	Else    Expr
}

type When struct{ Cond, Result Expr }

func (*Literal) expr()   {}
func (*Param) expr()     {}
func (*ColumnRef) expr() {}
func (*Unary) expr()     {}
func (*Binary) expr()    {}
func (*IsNull) expr()    {}
func (*In) expr()        {}
func (*Between) expr()   {}
func (*Like) expr()      {}
func (*Func) expr()      {}
func (*Case) expr()      {}
func (*Subquery) expr()  {}
func (*Collate) expr()   {}
func (*Exists) expr()    {}
func (*Row) expr()       {}
func (*IsTrue) expr()    {}
