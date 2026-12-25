package sql

import (
	"strconv"
	"strings"
)

// isOpAt reports whether the token n places ahead is the operator op.
func (p *parser) isOpAt(n int, op string) bool {
	t := p.peekAt(n)
	return t.kind == tOp && t.text == op
}

// isSelectStart reports whether a query follows: SELECT, VALUES, or WITH and
// the name of a common table expression.
func (p *parser) isSelectStart() bool {
	if p.isKw("SELECT") || p.isKw("VALUES") && p.isOpAt(1, "(") {
		return true
	}
	t := p.peekAt(1)
	return p.isKw("WITH") && (t.kind == tIdent || t.kind == tQuotedIdent)
}

// startsClause reports whether the word at the current position begins the
// next clause rather than being an alias. The words are not reserved: they
// count only in front of the words that continue the clause.
func (p *parser) startsClause() bool {
	t := p.peek()
	if t.kind != tIdent {
		return false
	}
	switch strings.ToUpper(t.text) {
	case "RIGHT", "FULL":
		return p.isKwAt(1, "JOIN") || p.isKwAt(1, "OUTER")
	case "NATURAL":
		for _, kw := range []string{"JOIN", "LEFT", "RIGHT", "FULL", "INNER", "CROSS"} {
			if p.isKwAt(1, kw) {
				return true
			}
		}
	case "USING":
		return p.isOpAt(1, "(")
	case "INDEXED":
		return p.isKwAt(1, "BY")
	case "FETCH":
		return p.isKwAt(1, "FIRST") || p.isKwAt(1, "NEXT")
	case "WINDOW":
		return p.isKwAt(2, "AS") && p.isOpAt(3, "(")
	}
	return false
}

// alias parses an optional alias: [AS] name.
func (p *parser) alias() (string, error) {
	as := p.acceptKw("AS")
	if t := p.peek(); t.kind == tString { // SELECT 1 'x', as in SQLite
		p.pos++
		return t.text, nil
	}
	if as {
		return p.ident()
	}
	if t := p.peek(); t.kind == tQuotedIdent || t.kind == tIdent && !reserved[strings.ToUpper(t.text)] && !p.startsClause() {
		return p.ident()
	}
	return "", nil
}

// parseSelectItems parses a select list (also used by RETURNING).
func (p *parser) parseSelectItems() ([]SelectItem, error) {
	var items []SelectItem
	for {
		var item SelectItem
		switch {
		case p.acceptOp("*"):
			item.Star = true
		case (p.peek().kind == tIdent || p.peek().kind == tQuotedIdent) && p.isOpAt(1, ".") && p.isOpAt(2, "*"):
			item.Star, item.StarTable = true, p.next().text
			p.pos += 2
		default:
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			item.Expr = e
			if p.isKw("AS") && p.peekAt(1).kind == tString {
				p.next()
				item.Alias = p.next().text
			} else if item.Alias, err = p.alias(); err != nil {
				return nil, err
			}
		}
		items = append(items, item)
		if !p.acceptOp(",") {
			return items, nil
		}
	}
}

// parseReturning parses an optional RETURNING clause.
func (p *parser) parseReturning() ([]SelectItem, error) {
	if !p.acceptKw("RETURNING") {
		return nil, nil
	}
	return p.parseSelectItems()
}

// parseWith parses the rest of a WITH clause (after WITH):
// [RECURSIVE] name [(columns)] AS (select), ...
func (p *parser) parseWith() (*With, error) {
	w := &With{}
	// RECURSIVE is the keyword unless it is itself the table's name.
	if p.isKw("RECURSIVE") && !p.isKwAt(1, "AS") && p.peekAt(1).text != "(" {
		p.next()
		w.Recursive = true
	}
	for {
		var c CTE
		var err error
		if c.Name, err = p.ident(); err != nil {
			return nil, err
		}
		for _, o := range w.CTEs {
			if strings.EqualFold(o.Name, c.Name) {
				return nil, p.errf("duplicate WITH table name %s", c.Name)
			}
		}
		if p.isOpAt(0, "(") {
			if c.Columns, err = p.parseColumnList(); err != nil {
				return nil, err
			}
		}
		if err := p.expectKw("AS"); err != nil {
			return nil, err
		}
		// Materialization hints are accepted and ignored.
		if !p.acceptKw("MATERIALIZED") {
			p.acceptKw("NOT", "MATERIALIZED")
		}
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		if c.Select, err = p.parseSelect(); err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		w.CTEs = append(w.CTEs, c)
		if !p.acceptOp(",") {
			return w, nil
		}
	}
}

// parseWithStmt parses a statement that starts with a WITH clause: a
// SELECT, INSERT, UPDATE or DELETE.
func (p *parser) parseWithStmt() (Stmt, error) {
	p.next()
	w, err := p.parseWith()
	if err != nil {
		return nil, err
	}
	var st Stmt
	switch {
	case p.isKw("SELECT"), p.isKw("VALUES"):
		st, err = p.parseSelect()
	case p.acceptKw("INSERT"), p.isKw("REPLACE"):
		st, err = p.parseInsert()
	case p.acceptKw("UPDATE"):
		st, err = p.parseUpdate()
	case p.acceptKw("DELETE"):
		st, err = p.parseDelete()
	default:
		return nil, p.errf("expected SELECT, INSERT, UPDATE or DELETE after WITH")
	}
	if err != nil {
		return nil, err
	}
	switch s := st.(type) {
	case *Select:
		s.With = w
	case *Insert:
		s.With = w
	case *Update:
		s.With = w
	case *Delete:
		s.With = w
	}
	return st, nil
}

// parseSelect parses a full SELECT: an optional WITH clause, one or more
// cores combined with set operators, then ORDER BY / LIMIT / OFFSET.
func (p *parser) parseSelect() (*Select, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	var with *With
	if p.acceptKw("WITH") {
		var err error
		if with, err = p.parseWith(); err != nil {
			return nil, err
		}
	}
	outer := p.winRefs // calls that name windows of an enclosing SELECT
	p.winRefs = nil
	defer func() { p.winRefs = outer }()
	s, windows, err := p.parseSelectCore()
	if err != nil {
		return nil, err
	}
	s.With = with
	for {
		var op string
		switch {
		case p.acceptKw("UNION", "ALL"):
			op = "UNION ALL"
		case p.acceptKw("UNION"):
			op = "UNION"
		case p.acceptKw("INTERSECT"):
			op = "INTERSECT"
		case p.acceptKw("EXCEPT"):
			op = "EXCEPT"
		}
		if op == "" {
			break
		}
		next, _, err := p.parseSelectCore()
		if err != nil {
			return nil, err
		}
		windows = nil
		if next.Compound == nil {
			s.Compound = append(s.Compound, SetOp{op, next})
			continue
		}
		// A VALUES list of several rows, itself a UNION ALL.
		if op == "UNION ALL" {
			more := next.Compound
			next.Compound = nil
			s.Compound = append(append(s.Compound, SetOp{op, next}), more...)
			continue
		}
		s.Compound = append(s.Compound, SetOp{op, &Select{
			Items: []SelectItem{{Star: true}},
			From:  &TableRef{Name: "values", Alias: "values", Sub: next},
		}})
	}
	if err := p.parseOrderLimit(&s.OrderBy, &s.Limit, &s.Offset); err != nil {
		return nil, err
	}
	return s, p.resolveWindows(windows)
}

// parseSelectCore parses SELECT ... [FROM ...] [WHERE ...] [GROUP BY ...]
// [HAVING ...] [WINDOW ...], or a VALUES list. It returns the windows the
// core names, which its ORDER BY may use too.
func (p *parser) parseSelectCore() (*Select, map[string]*Window, error) {
	if p.isKw("VALUES") {
		s, err := p.parseValues()
		return s, nil, err
	}
	if err := p.expectKw("SELECT"); err != nil {
		return nil, nil, err
	}
	s := &Select{}
	if p.acceptKw("DISTINCT") {
		s.Distinct = true
	} else if p.isKw("ALL") && !p.isOpAt(1, ",") && !p.isOpAt(1, ".") && !p.isKwAt(1, "FROM") && p.peekAt(1).kind != tEOF {
		p.next()
	}
	var err error
	if s.Items, err = p.parseSelectItems(); err != nil {
		return nil, nil, err
	}
	if p.acceptKw("FROM") {
		if s.From, s.Joins, err = p.parseFrom(); err != nil {
			return nil, nil, err
		}
	}
	if p.acceptKw("WHERE") {
		if s.Where, err = p.parseExpr(); err != nil {
			return nil, nil, err
		}
	}
	if p.acceptKw("GROUP", "BY") {
		if s.GroupBy, s.GroupSets, err = p.parseGroupBy(); err != nil {
			return nil, nil, err
		}
	}
	if p.acceptKw("HAVING") {
		if s.Having, err = p.parseExpr(); err != nil {
			return nil, nil, err
		}
	}
	windows := map[string]*Window{}
	if p.startsClause() && p.acceptKw("WINDOW") {
		for {
			name, err := p.ident()
			if err != nil {
				return nil, nil, err
			}
			if err := p.expectKw("AS"); err != nil {
				return nil, nil, err
			}
			w, err := p.parseWindow()
			if err != nil {
				return nil, nil, err
			}
			if err := p.resolveWindow(w, windows); err != nil {
				return nil, nil, err
			}
			key := strings.ToLower(name)
			if windows[key] != nil {
				return nil, nil, p.errf("duplicate window name %s", name)
			}
			windows[key] = w
			if !p.acceptOp(",") {
				break
			}
		}
	}
	return s, windows, p.resolveWindows(windows)
}

// parseValues parses VALUES (a, b), (c, d), ... as the equivalent
// SELECT a AS column1, b AS column2 UNION ALL SELECT c, d ...
func (p *parser) parseValues() (*Select, error) {
	if err := p.expectKw("VALUES"); err != nil {
		return nil, err
	}
	rows, err := p.parseValueRows()
	if err != nil {
		return nil, err
	}
	var first *Select
	for _, row := range rows {
		if len(row) != len(rows[0]) {
			return nil, p.errf("all VALUES must have the same number of terms")
		}
		s := &Select{Items: make([]SelectItem, len(row))}
		for i, e := range row {
			s.Items[i].Expr = e
			if first == nil {
				s.Items[i].Alias = "column" + strconv.Itoa(i+1)
			}
		}
		if first == nil {
			first = s
		} else {
			first.Compound = append(first.Compound, SetOp{"UNION ALL", s})
		}
	}
	return first, nil
}

// parseValueRows parses "(a, b), (c, d), ...".
func (p *parser) parseValueRows() ([][]Expr, error) {
	var rows [][]Expr
	for {
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		row, err := p.parseExprList()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		rows = append(rows, row)
		if !p.acceptOp(",") {
			return rows, nil
		}
	}
}

// ---- FROM ----

// parseFrom parses the tables and joins of a FROM clause.
func (p *parser) parseFrom() (*TableRef, []Join, error) {
	from, joins, err := p.parseFromItem()
	if err != nil {
		return nil, nil, err
	}
	for {
		j, ok, err := p.parseJoinOp()
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return from, joins, nil
		}
		tr, inner, err := p.parseFromItem()
		if err != nil {
			return nil, nil, err
		}
		j.Table = *tr
		switch {
		case j.Natural:
		case p.acceptKw("ON"):
			if j.On, err = p.parseExpr(); err != nil {
				return nil, nil, err
			}
		case p.isKw("USING") && p.isOpAt(1, "("):
			p.next()
			if j.Using, err = p.parseColumnList(); err != nil {
				return nil, nil, err
			}
		}
		if inner == nil {
			joins = append(joins, j)
			continue
		}
		// A parenthesised join on the right side. If everything is an inner
		// join the parentheses mean nothing; otherwise join its result.
		flat := !j.Left && !j.Right && !j.Natural && j.Using == nil
		for _, k := range inner {
			flat = flat && !k.Left && !k.Right && !k.Natural && k.Using == nil
		}
		if flat {
			joins = append(joins, Join{Table: *tr})
			joins = append(joins, inner...)
			if last := &joins[len(joins)-1]; last.On == nil {
				last.On = j.On
			} else if j.On != nil {
				last.On = &Binary{"AND", last.On, j.On}
			}
			continue
		}
		j.Table = TableRef{Nest: true, Sub: &Select{Items: []SelectItem{{Star: true}}, From: tr, Joins: inner}}
		joins = append(joins, j)
	}
}

// parseJoinOp parses a comma or [NATURAL] [LEFT | RIGHT | FULL | INNER |
// CROSS] [OUTER] JOIN.
func (p *parser) parseJoinOp() (j Join, ok bool, err error) {
	if p.acceptOp(",") {
		return j, true, nil
	}
	start := p.pos
	if p.isKw("NATURAL") && p.startsClause() {
		p.next()
		j.Natural = true
	}
	switch {
	case p.acceptKw("LEFT"):
		j.Left = true
		p.acceptKw("OUTER")
	case p.startsClause() && p.acceptKw("RIGHT"):
		j.Right = true
		p.acceptKw("OUTER")
	case p.startsClause() && p.acceptKw("FULL"):
		j.Left, j.Right = true, true
		p.acceptKw("OUTER")
	case p.acceptKw("INNER"), p.acceptKw("CROSS"):
	}
	if p.acceptKw("JOIN") {
		return j, true, nil
	}
	if p.pos != start {
		return j, false, p.errf("expected JOIN")
	}
	return j, false, nil
}

// parseFromItem parses a table, a table-valued function, a subquery or a
// parenthesised join, whose further tables are returned as joins.
func (p *parser) parseFromItem() (*TableRef, []Join, error) {
	if err := p.enter(); err != nil {
		return nil, nil, err
	}
	defer p.leave()
	tr := &TableRef{}
	var err error
	if p.isKw("LATERAL") && (p.isOpAt(1, "(") || p.peekAt(1).kind != tOp && p.isOpAt(2, "(")) {
		p.next()
		tr.Lateral = p.isOpAt(0, "(") // functions always are
	}
	if p.acceptOp("(") {
		if !p.isSelectStart() {
			if tr.Lateral {
				return nil, nil, p.errf("expected a SELECT after LATERAL (")
			}
			from, joins, err := p.parseFrom()
			if err != nil {
				return nil, nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, nil, err
			}
			if joins == nil && from.Alias == "" {
				from.Alias, err = p.alias()
			}
			return from, joins, err
		}
		if tr.Sub, err = p.parseSelect(); err != nil {
			return nil, nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, nil, err
		}
	} else {
		if tr.Name, err = p.tableName(&tr.Schema); err != nil {
			return nil, nil, err
		}
		if p.acceptOp("(") { // a table-valued function
			tr.Func = true
			if !p.acceptOp(")") {
				if tr.Args, err = p.parseExprList(); err != nil {
					return nil, nil, err
				}
				if err := p.expectOp(")"); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	if tr.Alias, err = p.alias(); err != nil {
		return nil, nil, err
	}
	if tr.Alias != "" && p.isOpAt(0, "(") { // AS alias (column, ...)
		if tr.Columns, err = p.parseColumnList(); err != nil {
			return nil, nil, err
		}
	}
	if tr.Sub != nil {
		if tr.Alias == "" {
			p.unnamed++ // no name can refer to it
			tr.Alias = "(subquery " + strconv.Itoa(p.unnamed) + ")"
		}
		tr.Name = tr.Alias
		return tr, nil, nil
	}
	return tr, nil, p.parseIndexHint(&tr.Index, &tr.NotIndexed)
}

// parseIndexHint parses INDEXED BY name or NOT INDEXED.
func (p *parser) parseIndexHint(name *string, not *bool) error {
	if p.acceptKw("INDEXED", "BY") {
		var err error
		*name, err = p.ident()
		return err
	}
	*not = p.acceptKw("NOT", "INDEXED")
	return nil
}

// ---- ORDER BY, LIMIT ----

func (p *parser) parseOrderItems() ([]OrderItem, error) {
	var items []OrderItem
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		oi := OrderItem{Expr: e}
		if p.acceptKw("DESC") {
			oi.Desc = true
		} else {
			p.acceptKw("ASC")
		}
		if p.acceptKw("NULLS", "FIRST") {
			oi.NullsFlip = oi.Desc
		} else if p.acceptKw("NULLS", "LAST") {
			oi.NullsFlip = !oi.Desc
		}
		items = append(items, oi)
		if !p.acceptOp(",") {
			return items, nil
		}
	}
}

// parseOrderLimit parses [ORDER BY ...] [LIMIT n [OFFSET m] | LIMIT m, n |
// OFFSET m [ROWS]] [FETCH FIRST n ROWS ONLY].
func (p *parser) parseOrderLimit(order *[]OrderItem, limit, offset *Expr) error {
	var err error
	if p.acceptKw("ORDER", "BY") {
		if *order, err = p.parseOrderItems(); err != nil {
			return err
		}
	}
	rows := func() { _ = p.acceptKw("ROWS") || p.acceptKw("ROW") }
	if p.acceptKw("LIMIT") {
		if *limit, err = p.parseExpr(); err != nil {
			return err
		}
		if p.acceptOp(",") { // LIMIT offset, count
			*offset = *limit
			*limit, err = p.parseExpr()
			return err
		}
	}
	if p.acceptKw("OFFSET") {
		if *offset, err = p.parseExpr(); err != nil {
			return err
		}
		rows()
	}
	if *limit == nil && p.isKw("FETCH") && p.startsClause() {
		p.pos += 2
		if p.isKw("ROW") || p.isKw("ROWS") {
			*limit = &Literal{int64(1)}
		} else if *limit, err = p.parseExpr(); err != nil {
			return err
		}
		rows()
		return p.expectKw("ONLY")
	}
	return nil
}

// ---- windows ----

// parseOver parses an optional OVER clause after a function call: OVER name
// or OVER ([name] [PARTITION BY ...] [ORDER BY ...] [frame]).
func (p *parser) parseOver(f *Func) error {
	if !p.isKw("OVER") {
		return nil
	}
	if t := p.peekAt(1); t.kind == tQuotedIdent || t.kind == tIdent && !reserved[strings.ToUpper(t.text)] {
		p.pos += 2
		f.Over = &Window{name: t.text}
	} else {
		p.next()
		var err error
		if f.Over, err = p.parseWindow(); err != nil {
			return err
		}
	}
	if f.Over.name != "" || f.Over.base != "" {
		p.winRefs = append(p.winRefs, f.Over)
	}
	return nil
}

// resolveWindows replaces the window names used so far by their definitions.
func (p *parser) resolveWindows(defs map[string]*Window) error {
	for _, w := range p.winRefs {
		if err := p.resolveWindow(w, defs); err != nil {
			return err
		}
	}
	p.winRefs = nil
	return nil
}

func (p *parser) resolveWindow(w *Window, defs map[string]*Window) error {
	name := w.name + w.base
	if name == "" {
		return nil
	}
	def := defs[strings.ToLower(name)]
	if def == nil {
		return p.errf("no such window: %s", name)
	}
	if w.name != "" {
		*w = *def
		return nil
	}
	switch {
	case w.PartitionBy != nil:
		return p.errf("cannot override PARTITION BY of window %s", name)
	case w.OrderBy != nil && def.OrderBy != nil:
		return p.errf("cannot override ORDER BY of window %s", name)
	case def.Frame != nil:
		return p.errf("cannot override the frame of window %s", name)
	}
	w.base = ""
	w.PartitionBy = def.PartitionBy
	if w.OrderBy == nil {
		w.OrderBy = def.OrderBy
	}
	return nil
}

// parseWindow parses a window definition in parentheses.
func (p *parser) parseWindow() (*Window, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	w := &Window{}
	var err error
	if t := p.peek(); t.kind == tQuotedIdent || t.kind == tIdent && !reserved[strings.ToUpper(t.text)] {
		// A window name is followed by ")" or a further clause.
		clause := false
		for _, kw := range []string{"ORDER", "PARTITION", "ROWS", "RANGE", "GROUPS"} {
			clause = clause || p.isKwAt(1, kw)
		}
		if p.isOpAt(1, ")") || clause {
			w.base = p.next().text
		}
	}
	if p.acceptKw("PARTITION", "BY") {
		if w.PartitionBy, err = p.parseExprList(); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("ORDER", "BY") {
		if w.OrderBy, err = p.parseOrderItems(); err != nil {
			return nil, err
		}
	}
	if rows, groups := p.isKw("ROWS"), p.isKw("GROUPS"); rows || groups || p.isKw("RANGE") {
		p.next()
		fr := &Frame{Rows: rows, Groups: groups, End: FrameBound{Kind: CurrentRow}}
		between := p.acceptKw("BETWEEN")
		if fr.Start, err = p.parseFrameBound(); err != nil {
			return nil, err
		}
		if between {
			if err := p.expectKw("AND"); err != nil {
				return nil, err
			}
			if fr.End, err = p.parseFrameBound(); err != nil {
				return nil, err
			}
		}
		if fr.Start.Kind == UnboundedFollowing || fr.End.Kind == UnboundedPreceding || fr.Start.Kind > fr.End.Kind {
			return nil, p.errf("invalid window frame")
		}
		if p.acceptKw("EXCLUDE") {
			switch {
			case p.acceptKw("NO", "OTHERS"):
			case p.acceptKw("CURRENT", "ROW"):
				fr.Exclude = "CURRENT ROW"
			case p.acceptKw("GROUP"):
				fr.Exclude = "GROUP"
			case p.acceptKw("TIES"):
				fr.Exclude = "TIES"
			default:
				return nil, p.errf("expected NO OTHERS, CURRENT ROW, GROUP or TIES")
			}
		}
		w.Frame = fr
	}
	return w, p.expectOp(")")
}

func (p *parser) parseFrameBound() (FrameBound, error) {
	switch {
	case p.acceptKw("UNBOUNDED", "PRECEDING"):
		return FrameBound{Kind: UnboundedPreceding}, nil
	case p.acceptKw("UNBOUNDED", "FOLLOWING"):
		return FrameBound{Kind: UnboundedFollowing}, nil
	case p.acceptKw("CURRENT", "ROW"):
		return FrameBound{Kind: CurrentRow}, nil
	}
	n, err := p.parseAdditive()
	if err != nil {
		return FrameBound{}, err
	}
	switch {
	case p.acceptKw("PRECEDING"):
		return FrameBound{Kind: Preceding, N: n}, nil
	case p.acceptKw("FOLLOWING"):
		return FrameBound{Kind: Following, N: n}, nil
	}
	return FrameBound{}, p.errf("expected PRECEDING or FOLLOWING")
}
