package engine

import (
	"container/heap"
	"fmt"
	"slices"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// This file implements common table expressions (WITH).
//
// A CTE is computed once per statement, the first time a FROM clause names
// it, and then scanned like a derived table. Its body sees the CTEs of the
// same WITH clause, also those after it, and those of enclosing statements.
// A body may also name itself: it must then be "initial SELECT(s) UNION [ALL]
// recursive SELECT(s)". (Without the word RECURSIVE, the name of an existing
// table stands for that table in the body.) It is computed as in SQLite: the rows of the initial part form a queue; rows
// are taken from the queue, added to the result and fed to the recursive
// part, whose rows join the queue, until it is empty. An ORDER BY on the
// body orders the queue (so it chooses depth- or breadth-first), LIMIT and
// OFFSET bound the result.
//
// CTEs that name each other in a circle are computed together in the same
// way, a generation of rows at a time: see computeMutual.

// cteScope is the chain of CTEs visible at some point of a statement
// (innermost first).
type cteScope struct {
	name   string // lower case
	def    *cteDef
	parent *cteScope
}

// cteDef is one CTE of the statement being executed.
type cteDef struct {
	name      string
	columns   []string // declared column names, if any
	sel       *sql.Select
	env       *cteScope // the CTEs its body sees
	recursive bool      // its name means itself in its body
	with      []*cteDef // all CTEs of the WITH clause
	deps      []*cteDef // those that its body names, once known
	outer     *outerCtx // the query enclosing the statement of the WITH

	done bool
	cols []string
	rows [][]any
	// The types and collations of the columns, for comparisons.
	types []value.Type
	colls []string
	// perRow: the body depends on the enclosing query's row, so it is
	// computed again for each.
	perRow bool

	// Set while a recursive CTE is computed.
	running bool
	recPart *sql.Select // the recursive SELECT that may name the CTE
	work    [][]any     // the rows that SELECT sees as the CTE
	levels  []*level    // the FROM levels reading work
}

// cte returns the visible CTE called name, or nil.
func (x *execCtx) cte(name string) *cteDef {
	if x.ctes == nil {
		return nil
	}
	name = strings.ToLower(name)
	for s := x.ctes; s != nil; s = s.parent {
		if s.name == name {
			return s.def
		}
	}
	return nil
}

// pushCTEs makes the CTEs of a WITH clause visible and returns a function
// that hides them again.
func (x *execCtx) pushCTEs(w *sql.With) func() {
	saved := x.ctes
	if w != nil {
		defs := make([]*cteDef, len(w.CTEs))
		for i := range w.CTEs {
			c := &w.CTEs[i]
			defs[i] = &cteDef{name: c.Name, columns: c.Columns, sel: c.Select, with: defs, outer: x.outer}
			defs[i].recursive = w.Recursive || x.cte(c.Name) == nil && x.cat.findTable("", c.Name) == nil && x.cat.findView("", c.Name) == nil
		}
		// scope returns the chain of the CTEs without one of them.
		scope := func(without *cteDef) *cteScope {
			env := saved
			for _, d := range defs {
				if d != without {
					env = &cteScope{name: strings.ToLower(d.name), def: d, parent: env}
				}
			}
			return env
		}
		x.ctes = scope(nil)
		for _, d := range defs {
			if d.env = x.ctes; !d.recursive {
				d.env = scope(d)
			}
		}
	}
	return func() { x.ctes = saved }
}

// cycle returns the CTEs that the body of def depends on and that depend on
// def: just def if it is recursive by itself, nil if it is not recursive.
func (def *cteDef) cycle() []*cteDef {
	reach := func(from *cteDef) map[*cteDef]bool {
		seen, todo := map[*cteDef]bool{}, []*cteDef{from}
		for len(todo) > 0 {
			d := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			if d.deps == nil {
				d.deps = []*cteDef{}
				for _, o := range d.with {
					if (o != d || d.recursive) && selectRefersTo(d.sel, o.name) {
						d.deps = append(d.deps, o)
					}
				}
			}
			for _, o := range d.deps {
				if !seen[o] {
					seen[o] = true
					todo = append(todo, o)
				}
			}
		}
		return seen
	}
	mine := reach(def)
	if !mine[def] {
		return nil
	}
	var out []*cteDef
	for _, d := range def.with {
		if mine[d] && reach(d)[def] {
			out = append(out, d)
		}
	}
	return out
}

// cteSource returns the CTE as a derived table called alias, computing it on
// first use.
func (x *execCtx) cteSource(def *cteDef, alias string, filters func() []derivedFilter) (source, error) {
	s := source{alias: alias}
	if !def.done && !def.running && !def.perRow {
		tmp, pushed, err := x.filteredCTE(def, filters())
		if err != nil {
			return s, err
		}
		if pushed != nil {
			s.t, s.virtual, s.pushed = virtualTable(alias, tmp.cols, tmp.types, tmp.colls), notNil(tmp.rows), pushed
			return s, nil
		}
	}
	rows := def.rows
	switch {
	case def.running:
		// A reference from inside its own (recursive) body.
		if def.recPart == nil || x.curSelect != def.recPart {
			return s, fmt.Errorf("bangdb: recursive reference to %s must be in the FROM clause of a recursive SELECT (not in a subquery)", def.name)
		}
		rows, s.rec = def.work, def
	case !def.done && !def.perRow:
		dep, err := dependsOn(def.outer, func() error { return x.computeCTE(def) })
		if err != nil {
			return s, err
		}
		if rows = def.rows; dep {
			def.done, def.rows, rows = false, nil, nil
			if def.perRow = true; def.cols == nil {
				if err := x.describeCTE(def); err != nil {
					return s, err
				}
			}
		}
	}
	if def.perRow {
		y := *x
		s.lazy = func() ([][]any, error) {
			tmp := def.copy(def.sel)
			err := y.computeCTE(tmp)
			return notNil(tmp.rows), err
		}
	}
	s.t, s.virtual = virtualTable(alias, def.cols, def.types, def.colls), notNil(rows)
	return s, nil
}

// copy returns def with another body, not yet computed.
func (def *cteDef) copy(sel *sql.Select) *cteDef {
	copies := map[*cteDef]*cteDef{}
	add := func(d *cteDef, sel *sql.Select) {
		copies[d] = &cteDef{name: d.name, columns: d.columns, sel: sel, recursive: d.recursive, env: d.env, with: slices.Clone(d.with), outer: d.outer}
	}
	add(def, sel)
	// Where bodies name def, let them find the copy.
	for _, d := range def.cycle() {
		if d != def {
			add(d, d.sel)
		}
	}
	var replace func(s *cteScope) *cteScope
	replace = func(s *cteScope) *cteScope {
		if s == nil {
			return nil
		}
		d, parent := copies[s.def], replace(s.parent)
		if d == nil && parent == s.parent {
			return s
		} else if d == nil {
			d = s.def
		}
		return &cteScope{name: s.name, def: d, parent: parent}
	}
	for _, c := range copies {
		c.env = replace(c.env)
		for i, d := range c.with {
			if copies[d] != nil {
				c.with[i] = copies[d]
			}
		}
	}
	return copies[def]
}

// describeCTE finds the columns of def by planning its first SELECT.
func (x *execCtx) describeCTE(def *cteDef) error {
	ctes, outer := x.ctes, x.outer
	x.ctes, x.outer = def.env, def.outer
	defer func() { x.ctes, x.outer = ctes, outer }()
	head := *def.sel
	head.Compound, head.OrderBy, head.Limit, head.Offset = nil, nil, nil, nil
	run, err := x.prepareSelect(&head)
	if err != nil {
		return err
	}
	return def.describe(Result{Columns: run.p.cols, outTypes: run.p.outTypes, colls: run.p.colls})
}

// describe sets the columns of def from those of its body.
func (def *cteDef) describe(res Result) (err error) {
	def.types, def.colls = res.outTypes, res.colls
	def.cols, err = def.columnNames(res.Columns)
	return err
}

// computeCTE runs the body of def.
func (x *execCtx) computeCTE(def *cteDef) error {
	x.fkDepth++
	ctes, outer, cur := x.ctes, x.outer, x.curSelect
	x.ctes, x.outer = def.env, def.outer
	defer func() {
		x.fkDepth--
		x.ctes, x.outer, x.curSelect = ctes, outer, cur
	}()
	if x.fkDepth > maxFKDepth {
		return fmt.Errorf("bangdb: WITH table %s is nested too deeply", def.name)
	}
	switch cycle := def.cycle(); len(cycle) {
	case 0:
	case 1:
		return x.computeRecursive(def)
	default:
		return x.computeMutual(cycle)
	}
	res, err := x.execSelect(def.sel)
	if err != nil {
		return err
	}
	if err := def.describe(res); err != nil {
		return err
	}
	def.rows, def.done = res.Rows, true
	return nil
}

// trimBangdb removes the "bangdb: " prefix of an error that is going to be
// wrapped in another message.
func trimBangdb(err error) error {
	if msg := err.Error(); strings.HasPrefix(msg, "bangdb: ") {
		return &retitled{strings.TrimPrefix(msg, "bangdb: "), err}
	}
	return err
}

// retitled is an error shown with another text.
type retitled struct {
	msg string
	err error
}

func (r *retitled) Error() string { return r.msg }
func (r *retitled) Unwrap() error { return r.err }

// errf is an error about the definition of def.
func (def *cteDef) errf(format string, args ...any) error {
	return fmt.Errorf("bangdb: WITH table %s: %s", def.name, fmt.Sprintf(format, args...))
}

// columnNames applies the declared column names to a body returning cols.
func (def *cteDef) columnNames(cols []string) ([]string, error) {
	if len(def.columns) == 0 {
		return cols, nil
	}
	if len(def.columns) != len(cols) {
		return nil, fmt.Errorf("bangdb: WITH table %s has %d column names but its SELECT returns %d columns", def.name, len(def.columns), len(cols))
	}
	return def.columns, nil
}

// computeRecursive computes a CTE whose body names itself.
func (x *execCtx) computeRecursive(def *cteDef) error {
	body := def.sel
	defer x.pushCTEs(body.With)() // a WITH inside the body
	parts := []*sql.Select{body}
	for _, op := range body.Compound {
		parts = append(parts, op.Select)
	}
	refers := func(i int) bool {
		p := parts[i]
		if i == 0 { // the head without the other parts and the WITH
			head := *body
			head.With, head.Compound, head.OrderBy, head.Limit, head.Offset = nil, nil, nil, nil, nil
			p = &head
		}
		return selectRefersTo(p, def.name)
	}
	first := 0 // the first recursive part
	for i := range parts {
		if refers(i) {
			first = i
			break
		}
	}
	if first == 0 {
		return def.errf("the recursive table needs a non-recursive SELECT first: SELECT ... UNION [ALL] SELECT ... FROM %s", def.name)
	}
	distinct := false
	for i := first; i < len(parts); i++ {
		if !refers(i) {
			return def.errf("a non-recursive SELECT cannot follow a recursive one")
		}
		switch body.Compound[i-1].Op {
		case "UNION":
			distinct = true
		case "UNION ALL":
		default:
			return def.errf("a recursive SELECT must be combined with UNION or UNION ALL, not %s", body.Compound[i-1].Op)
		}
	}

	// The copies of statements made here must not fill the plan cache.
	plans := x.plans
	x.plans = nil
	defer func() { x.plans = plans }()

	initial := *body
	initial.With, initial.Compound = nil, body.Compound[:first-1]
	initial.OrderBy, initial.Limit, initial.Offset = nil, nil, nil
	res, err := x.execSelect(&initial)
	if err != nil {
		return err
	}
	if err := def.describe(res); err != nil {
		return err
	}
	limit, offset, err := x.limits(body)
	if err != nil {
		return err
	}
	order, err := compoundOrders(body.OrderBy, def.cols, def.colls)
	if err != nil {
		return def.errf("%v", trimBangdb(err))
	}

	// Plan the recursive parts; each reads the CTE through one level, whose
	// rows are replaced before every run.
	def.running = true
	defer func() { def.running, def.recPart, def.work, def.levels = false, nil, nil, nil }()
	var runs []*selectRun
	for _, p := range parts[first:] {
		n := len(def.levels)
		def.recPart = p
		run, err := x.prepareSelect(p)
		if err != nil {
			return err
		}
		if len(run.p.cols) != len(def.cols) {
			return def.errf("the recursive SELECT returns %d columns, the initial one %d", len(run.p.cols), len(def.cols))
		}
		if len(def.levels) != n+1 {
			return def.errf("a recursive SELECT must name %s exactly once in its FROM clause", def.name)
		}
		runs = append(runs, run)
	}
	def.recPart = nil

	var seen map[string]bool
	if distinct {
		seen = map[string]bool{}
	}
	fresh := func(row []any) bool {
		if seen == nil {
			return true
		}
		k := rowKey(row, def.colls)
		if seen[k] {
			return false
		}
		seen[k] = true
		return true
	}
	var out [][]any
	skipped := int64(0)
	// emit adds a row to the result; false: the LIMIT is reached.
	emit := func(row []any) bool {
		if limit >= 0 && int64(len(out)) >= limit {
			return false
		}
		if skipped < offset {
			skipped++
			return true
		}
		out = append(out, row)
		return limit < 0 || int64(len(out)) < limit
	}
	// step feeds rows to the recursive parts and passes on what they return.
	step := func(rows [][]any, add func(row []any)) error {
		for _, l := range def.levels {
			l.virtual = rows
			if l.acc != nil && l.acc.kind == accHash {
				l.acc.hash = nil // built from the previous rows
			}
		}
		for _, run := range runs {
			err := x.runSelect(run, func(vals []any) (bool, error) {
				if fresh(vals) {
					add(vals)
				}
				return true, nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	finish := func() error {
		def.rows, def.done = out, true
		return nil
	}

	var queue [][]any
	for _, row := range res.Rows {
		if fresh(row) {
			queue = append(queue, row)
		}
	}
	if limit == 0 {
		return finish()
	}
	if len(order) == 0 {
		// First in, first out: a whole generation at a time.
		for len(queue) > 0 {
			for _, row := range queue {
				if !emit(row) {
					return finish()
				}
			}
			var next [][]any
			if err := step(queue, func(row []any) { next = append(next, row) }); err != nil {
				return err
			}
			queue = next
		}
		return finish()
	}
	// Ordered: the smallest row of the queue goes next, one at a time.
	q := &rowQueue{order: order}
	for _, row := range queue {
		q.add(row)
	}
	for q.Len() > 0 {
		row := heap.Pop(q).(queuedRow).row
		if !emit(row) {
			break
		}
		if err := step([][]any{row}, q.add); err != nil {
			return err
		}
	}
	return finish()
}

// computeMutual computes CTEs that name each other. Every SELECT of their
// bodies names at most one of them, once and in its FROM clause; those that
// name none give the first rows. The new rows of a CTE are then fed to the
// SELECTs that name it until there are no more.
func (x *execCtx) computeMutual(cycle []*cteDef) error {
	plans, saved := x.plans, x.ctes
	x.plans = nil // the copies of statements made here must not fill it
	defer func() { x.plans, x.ctes = plans, saved }()

	type part struct {
		def, reads *cteDef
		first      bool // of its body: it names the columns
		sel        *sql.Select
		run        *selectRun
		level      *level // of reads
	}
	type table struct {
		rows, fresh [][]any
		seen        map[string]bool // UNION: the rows so far
		width       int             // number of columns, once known
	}
	var parts []*part
	tables := map[*cteDef]*table{}
	for _, d := range cycle {
		body, t := d.sel, &table{}
		if len(body.OrderBy) > 0 || body.Limit != nil || body.Offset != nil {
			return d.errf("ORDER BY and LIMIT are not possible in tables that refer to each other")
		}
		head := *body
		head.With, head.Compound = nil, nil
		sels := []*sql.Select{&head}
		for _, op := range body.Compound {
			sels = append(sels, op.Select)
			switch op.Op {
			case "UNION":
				t.seen = map[string]bool{}
			case "UNION ALL":
			default:
				return d.errf("a recursive SELECT must be combined with UNION or UNION ALL, not %s", op.Op)
			}
		}
		for i, sel := range sels {
			p := &part{def: d, first: i == 0, sel: sel}
			for _, m := range cycle {
				if !selectRefersTo(sel, m.name) {
					continue
				}
				if p.reads != nil {
					return d.errf("a recursive SELECT can only name one of the tables that refer to each other, not %s and %s", p.reads.name, m.name)
				}
				p.reads = m
			}
			parts = append(parts, p)
		}
		tables[d] = t
		d.running, d.cols = true, outputNames(&head, d.columns) // nil if not known yet
	}
	defer func() {
		for _, d := range cycle {
			d.running, d.recPart, d.levels = false, nil, nil
		}
	}()
	// add adds a row to the CTE.
	add := func(d *cteDef, row []any) {
		t := tables[d]
		if t.seen != nil {
			k := rowKey(row, d.colls)
			if t.seen[k] {
				return
			}
			t.seen[k] = true
		}
		t.rows, t.fresh = append(t.rows, row), append(t.fresh, row)
	}
	// describe notes the columns of a SELECT.
	describe := func(p *part, res Result) error {
		d, t, n := p.def, tables[p.def], len(res.Columns)
		if t.width == 0 {
			if _, err := d.columnNames(res.Columns); err != nil {
				return err
			}
			t.width, d.types, d.colls = n, res.outTypes, res.colls
		} else if n != t.width {
			return d.errf("its SELECTs return %d and %d columns", t.width, n)
		}
		if p.first && d.cols == nil {
			d.cols = res.Columns
		}
		return nil
	}
	in := func(d *cteDef, fn func() error) error { // with the names visible in d
		x.ctes = d.env
		defer x.pushCTEs(d.sel.With)()
		return fn()
	}
	todo := []*part{}
	for _, p := range parts {
		if p.reads != nil {
			todo = append(todo, p)
			continue
		}
		err := in(p.def, func() error {
			res, err := x.execSelect(p.sel)
			if err == nil {
				err = describe(p, res)
			}
			for _, row := range res.Rows {
				add(p.def, row)
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	// Plan the others once the columns of the table they read are known.
	recursive := todo
	for len(todo) > 0 {
		var later []*part
		for _, p := range todo {
			if p.reads.cols == nil || tables[p.reads].width == 0 {
				later = append(later, p)
				continue
			}
			n := len(p.reads.levels)
			p.reads.recPart = p.sel
			err := in(p.def, func() (err error) {
				p.run, err = x.prepareSelect(p.sel)
				return err
			})
			p.reads.recPart = nil
			if err != nil {
				return err
			}
			if len(p.reads.levels) != n+1 {
				return p.def.errf("a recursive SELECT must name %s exactly once in its FROM clause", p.reads.name)
			}
			p.level = p.reads.levels[n]
			if err := describe(p, Result{Columns: p.run.p.cols, outTypes: p.run.p.outTypes, colls: p.run.p.colls}); err != nil {
				return err
			}
		}
		if len(later) == len(todo) {
			return todo[0].def.errf("circular reference: a non-recursive SELECT is needed to start with")
		}
		todo = later
	}
	for more := true; more; {
		more = false
		fresh := map[*cteDef][][]any{}
		for d, t := range tables {
			fresh[d], t.fresh = t.fresh, nil
		}
		for _, p := range recursive {
			rows := fresh[p.reads]
			if len(rows) == 0 {
				continue
			}
			more = true
			p.level.virtual = rows
			if p.level.acc != nil && p.level.acc.kind == accHash {
				p.level.acc.hash = nil
			}
			err := x.runSelect(p.run, func(row []any) (bool, error) {
				add(p.def, row)
				return true, nil
			})
			if err != nil {
				return err
			}
		}
	}
	for d, t := range tables {
		d.rows, d.done = t.rows, true
	}
	return nil
}

// rowQueue is the queue of an ordered recursive CTE: a heap by the ORDER
// BY columns, then by arrival.
type rowQueue struct {
	order []compoundOrder
	rows  []queuedRow
	seq   int64
}

type queuedRow struct {
	row []any
	seq int64
}

func (q *rowQueue) add(row []any) {
	q.seq++
	heap.Push(q, queuedRow{row, q.seq})
}

func (q *rowQueue) Len() int      { return len(q.rows) }
func (q *rowQueue) Swap(i, j int) { q.rows[i], q.rows[j] = q.rows[j], q.rows[i] }
func (q *rowQueue) Push(v any)    { q.rows = append(q.rows, v.(queuedRow)) }

func (q *rowQueue) Pop() any {
	n := len(q.rows) - 1
	v := q.rows[n]
	q.rows[n] = queuedRow{}
	q.rows = q.rows[:n]
	return v
}

func (q *rowQueue) Less(i, j int) bool {
	a, b := q.rows[i], q.rows[j]
	if c := compareCompound(q.order, a.row, b.row); c != 0 {
		return c < 0
	}
	return a.seq < b.seq
}

// selectRefersTo reports whether s names the table called name in a FROM
// clause, at any depth.
func selectRefersTo(s *sql.Select, name string) bool {
	if s == nil {
		return false
	}
	if s.With != nil {
		for _, c := range s.With.CTEs {
			if selectRefersTo(c.Select, name) {
				return true
			}
		}
		for _, c := range s.With.CTEs {
			if strings.EqualFold(c.Name, name) {
				return false // hidden by a CTE of the same name
			}
		}
	}
	ref := func(t *sql.TableRef) bool {
		if t.Sub != nil {
			return selectRefersTo(t.Sub, name)
		}
		return !t.Func && strings.EqualFold(t.Name, name)
	}
	if s.From != nil && ref(s.From) {
		return true
	}
	exprs := []sql.Expr{s.Where, s.Having, s.Limit, s.Offset}
	for i := range s.Joins {
		if ref(&s.Joins[i].Table) {
			return true
		}
		exprs = append(exprs, s.Joins[i].On)
	}
	for _, it := range s.Items {
		exprs = append(exprs, it.Expr)
	}
	exprs = append(exprs, s.GroupBy...)
	for _, o := range s.OrderBy {
		exprs = append(exprs, o.Expr)
	}
	for _, e := range exprs {
		found := false
		walk(e, func(n sql.Expr) {
			switch q := n.(type) {
			case *sql.Subquery:
				found = found || selectRefersTo(q.Select, name)
			case *sql.Exists:
				found = found || selectRefersTo(q.Select, name)
			case *sql.In:
				found = found || selectRefersTo(q.Sub, name)
			}
		})
		if found {
			return true
		}
	}
	for _, op := range s.Compound {
		if selectRefersTo(op.Select, name) {
			return true
		}
	}
	return false
}
