package sql

import (
	"encoding/hex"
	"strconv"
	"strings"
)

// maxDepth limits the nesting of expressions and subqueries, so that a
// hostile query cannot exhaust the stack.
const maxDepth = 1000

// enter counts a nesting level; every successful call is paired with leave.
func (p *parser) enter() error {
	if p.depth >= maxDepth {
		return p.errf("expression or subquery nested too deeply (limit %d)", maxDepth)
	}
	p.depth++
	return nil
}

func (p *parser) leave() { p.depth-- }

func (p *parser) parseExprList() ([]Expr, error) {
	var list []Expr
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		list = append(list, e)
		if !p.acceptOp(",") {
			return list, nil
		}
	}
}

// parseExpr parses an expression. Precedence, from low to high, is that of
// SQLite: OR; AND; NOT; = != IS IN LIKE BETWEEN ...; < <= > >=; & | << >>;
// + -; * / %; || -> ->>; COLLATE; the unary operators - + ~.
func (p *parser) parseExpr() (Expr, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	return p.parseOr()
}

func (p *parser) parseOr() (Expr, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.acceptKw("OR") {
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &Binary{"OR", l, r}
	}
	return l, nil
}

func (p *parser) parseAnd() (Expr, error) {
	l, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.acceptKw("AND") {
		r, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l = &Binary{"AND", l, r}
	}
	return l, nil
}

func (p *parser) parseNot() (Expr, error) {
	if p.acceptKw("NOT") {
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		x, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &Unary{"NOT", x}, nil
	}
	return p.parseEquality()
}

// isOperatorKw reports whether the non-reserved word kw, read after an
// expression, is an operator: something that can start its operand follows.
// (Otherwise it is an alias, as in SELECT x glob FROM t.)
func (p *parser) isOperatorKw(kw string) bool {
	if !p.isKw(kw) {
		return false
	}
	switch t := p.peekAt(1); t.kind {
	case tEOF:
		return false
	case tOp:
		return t.text == "(" || t.text == "-" || t.text == "+" || t.text == "~"
	case tIdent:
		switch u := strings.ToUpper(t.text); u {
		case "NULL", "CASE", "EXISTS", "NOT", "LEFT", "LIKE":
			return true
		default:
			return !reserved[u]
		}
	}
	return true
}

// parseEquality parses the operators on the level of "=".
func (p *parser) parseEquality() (Expr, error) {
	l, err := p.parseRelational()
	if err != nil {
		return nil, err
	}
	for {
		if t := p.peek(); t.kind == tOp && (t.text == "=" || t.text == "!=") {
			p.next()
			if q, err := p.parseQuantified(l, t.text); err != nil {
				return nil, err
			} else if q != nil {
				l = q
				continue
			}
			r, err := p.parseRelational()
			if err != nil {
				return nil, err
			}
			l = &Binary{t.text, l, r}
			continue
		}
		if p.acceptKw("IS") {
			if l, err = p.parseIs(l); err != nil {
				return nil, err
			}
			continue
		}
		if p.acceptKw("ISNULL") {
			l = &IsNull{l, false}
			continue
		}
		if p.acceptKw("NOTNULL") || p.acceptKw("NOT", "NULL") {
			l = &IsNull{l, true}
			continue
		}
		not := false
		if p.isKw("NOT") {
			for _, kw := range []string{"IN", "LIKE", "BETWEEN", "GLOB", "REGEXP"} {
				not = not || p.isKwAt(1, kw)
			}
			if !not {
				return l, nil
			}
			p.next()
		}
		switch {
		case p.acceptKw("IN"):
			if l, err = p.parseIn(l, not); err != nil {
				return nil, err
			}
		case p.isKw("LIKE"), p.isOperatorKw("GLOB"), p.isOperatorKw("REGEXP"):
			lk := &Like{Op: strings.ToUpper(p.next().text), X: l, Not: not}
			if lk.Pattern, err = p.parseRelational(); err != nil {
				return nil, err
			}
			if p.isOperatorKw("ESCAPE") {
				if lk.Op != "LIKE" {
					return nil, p.errf("ESCAPE is only allowed with LIKE")
				}
				p.next()
				if lk.Escape, err = p.parseRelational(); err != nil {
					return nil, err
				}
			}
			l = lk
		case p.acceptKw("BETWEEN"):
			lo, err := p.parseRelational()
			if err != nil {
				return nil, err
			}
			if err := p.expectKw("AND"); err != nil {
				return nil, err
			}
			hi, err := p.parseRelational()
			if err != nil {
				return nil, err
			}
			l = &Between{l, lo, hi, not}
		default:
			if not {
				return nil, p.errf("expected an operator after NOT")
			}
			return l, nil
		}
	}
}

// parseIs parses the rest of "l IS ...".
func (p *parser) parseIs(l Expr) (Expr, error) {
	not := p.acceptKw("NOT")
	truth := false // IS TRUE, IS FALSE: a test of the truth value
	if p.acceptKw("DISTINCT", "FROM") {
		not = !not // IS NOT DISTINCT FROM is IS
	} else if p.isKw("TRUE") || p.isKw("FALSE") {
		truth = true
	}
	want, start := p.isKw("TRUE"), p.pos
	r, err := p.parseRelational()
	if err != nil {
		return nil, err
	}
	if truth && p.pos == start+1 {
		return &IsTrue{X: l, Want: want, Not: not}, nil
	}
	if lit, ok := r.(*Literal); ok && lit.Value == nil {
		return &IsNull{l, not}, nil
	}
	if not {
		return &Binary{"IS NOT", l, r}, nil
	}
	return &Binary{"IS", l, r}, nil
}

// parseIn parses the rest of "l [NOT] IN ...".
func (p *parser) parseIn(l Expr, not bool) (Expr, error) {
	if !p.acceptOp("(") {
		// x IN table: the table has one column.
		tr := &TableRef{}
		var err error
		if tr.Name, err = p.tableName(&tr.Schema); err != nil {
			return nil, err
		}
		if p.acceptOp("(") {
			tr.Func = true
			if !p.acceptOp(")") {
				if tr.Args, err = p.parseExprList(); err != nil {
					return nil, err
				}
				if err := p.expectOp(")"); err != nil {
					return nil, err
				}
			}
		}
		return &In{X: l, Sub: &Select{Items: []SelectItem{{Star: true}}, From: tr}, Not: not}, nil
	}
	if p.isSelectStart() {
		sub, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		return &In{X: l, Sub: sub, Not: not}, p.expectOp(")")
	}
	in := &In{X: l, List: []Expr{}, Not: not}
	if p.acceptOp(")") { // the empty list: always false
		return in, nil
	}
	var err error
	if in.List, err = p.parseExprList(); err != nil {
		return nil, err
	}
	return in, p.expectOp(")")
}

// parseQuantified parses the rest of "l op ANY (SELECT ...)", also written
// SOME, or "l op ALL (SELECT ...)". It returns nil if there is none.
func (p *parser) parseQuantified(l Expr, op string) (Expr, error) {
	all := p.isKw("ALL")
	if !all && !p.isKw("ANY") && !p.isKw("SOME") {
		return nil, nil
	}
	start := p.pos
	p.next()
	if !p.acceptOp("(") || !p.isSelectStart() {
		p.pos = start // a function or a column
		return nil, nil
	}
	sub, err := p.parseSelect()
	if err != nil {
		return nil, err
	}
	in := &In{X: l, Sub: sub, Op: op, All: all}
	if op == "=" && !all || op == "!=" && all {
		in = &In{X: l, Sub: sub, Not: all}
	}
	return in, p.expectOp(")")
}

// binaryLevel parses a left-associative level of binary operators.
func (p *parser) binaryLevel(sub func() (Expr, error), ops ...string) (Expr, error) {
	l, err := sub()
	if err != nil {
		return nil, err
	}
next:
	for {
		if t := p.peek(); t.kind == tOp {
			for _, op := range ops {
				if t.text == op {
					p.next()
					if op[0] == '<' && op != "<<" || op[0] == '>' && op != ">>" {
						if q, err := p.parseQuantified(l, op); err != nil {
							return nil, err
						} else if q != nil {
							l = q
							continue next
						}
					}
					r, err := sub()
					if err != nil {
						return nil, err
					}
					l = &Binary{op, l, r}
					continue next
				}
			}
		}
		return l, nil
	}
}

func (p *parser) parseRelational() (Expr, error) {
	return p.binaryLevel(p.parseBitwise, "<", "<=", ">", ">=")
}

func (p *parser) parseBitwise() (Expr, error) {
	return p.binaryLevel(p.parseAdditive, "&", "|", "<<", ">>")
}

func (p *parser) parseAdditive() (Expr, error) {
	return p.binaryLevel(p.parseMultiplicative, "+", "-")
}

func (p *parser) parseMultiplicative() (Expr, error) {
	return p.binaryLevel(p.parseConcat, "*", "/", "%")
}

func (p *parser) parseConcat() (Expr, error) {
	return p.binaryLevel(p.parseCollate, "||", "->", "->>")
}

func (p *parser) parseCollate() (Expr, error) {
	x, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.acceptKw("COLLATE") {
		name, err := p.collationName()
		if err != nil {
			return nil, err
		}
		x = &Collate{X: x, Name: name}
	}
	return x, nil
}

func (p *parser) parseUnary() (Expr, error) {
	op := ""
	for _, o := range []string{"-", "+", "~"} {
		if p.acceptOp(o) {
			op = o
			break
		}
	}
	if op == "" {
		x, err := p.parsePostfix()
		if err != nil {
			return nil, err
		}
		if lit, ok := x.(*Literal); ok {
			if _, big := lit.Value.(uint64); big {
				return nil, p.errf("integer literal out of range")
			}
		}
		return x, nil
	}
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	if op == "+" {
		return p.parseUnary()
	}
	parse := p.parseUnary
	number := p.peek().kind == tNumber
	if number {
		parse = p.parsePostfix
	}
	x, err := parse()
	if err != nil {
		return nil, err
	}
	// Fold negative numeric literals so that -9223372036854775808 works.
	if lit, ok := x.(*Literal); ok {
		switch v := lit.Value.(type) {
		case int64:
			if op == "-" && v != -1<<63 {
				return &Literal{-v}, nil
			}
		case float64:
			if op == "-" {
				return &Literal{-v}, nil
			}
		case uint64:
			if op == "-" && v == 1<<63 {
				return &Literal{int64(-1 << 63)}, nil
			}
			return nil, p.errf("integer literal out of range")
		}
	}
	return &Unary{op, x}, nil
}

// parsePostfix parses a primary expression and any "::type" casts after it.
func (p *parser) parsePostfix() (Expr, error) {
	x, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for p.acceptOp("::") {
		t := p.next() // one word: x::double precision is not supported
		if t.kind != tIdent {
			return nil, &SyntaxError{t.pos, "expected a type name after ::"}
		}
		name, err := p.typeArgs(t.text)
		if err != nil {
			return nil, err
		}
		x = &Func{Name: "CAST", Args: []Expr{x, &Literal{name}}}
	}
	return x, nil
}

// typeArgs appends the optional arguments of a type name: DECIMAL(10,2).
func (p *parser) typeArgs(name string) (string, error) {
	if !p.acceptOp("(") {
		return name, nil
	}
	var args []string
	for {
		t := p.next()
		if t.kind != tNumber && t.kind != tIdent {
			return "", &SyntaxError{t.pos, "expected a type argument"}
		}
		args = append(args, t.text)
		if !p.acceptOp(",") {
			return name + "(" + strings.Join(args, ",") + ")", p.expectOp(")")
		}
	}
}

// collationName parses a collation: NOCASE, RTRIM or BINARY.
func (p *parser) collationName() (string, error) {
	t := p.next()
	name := strings.ToUpper(t.text)
	switch name {
	case "NOCASE", "RTRIM", "BINARY":
		return name, nil
	}
	return "", &SyntaxError{t.pos, "unknown collation " + t.text + " (use NOCASE, RTRIM or BINARY)"}
}

func (p *parser) parseNumber(t token) (Expr, error) {
	if len(t.text) > 2 && (t.text[1] == 'x' || t.text[1] == 'X') {
		// Up to 64 bits in two's complement, as in SQLite.
		u, err := strconv.ParseUint(t.text[2:], 16, 64)
		if err != nil {
			return nil, &SyntaxError{t.pos, "hex literal too big: " + t.text}
		}
		return &Literal{int64(u)}, nil
	}
	if !strings.ContainsAny(t.text, ".eE") {
		if i, err := strconv.ParseInt(t.text, 10, 64); err == nil {
			return &Literal{i}, nil
		}
		if u, err := strconv.ParseUint(t.text, 10, 64); err == nil && u == 1<<63 {
			return &Literal{u}, nil // only valid after unary minus
		}
	}
	f, err := strconv.ParseFloat(t.text, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
			return nil, &SyntaxError{t.pos, "invalid number " + t.text}
		}
	}
	return &Literal{f}, nil // out of range: +Inf, as in SQLite
}

func (p *parser) parsePrimary() (Expr, error) {
	t := p.peek()
	switch t.kind {
	case tNumber:
		p.next()
		return p.parseNumber(t)
	case tString:
		p.next()
		return &Literal{t.text}, nil
	case tBlob:
		p.next()
		b, _ := hex.DecodeString(t.text)
		return &Literal{b}, nil
	case tParam:
		p.next()
		return p.param(t)
	case tOp:
		if t.text == "(" {
			p.next()
			if p.isSelectStart() {
				sub, err := p.parseSelect()
				if err != nil {
					return nil, err
				}
				return &Subquery{Select: sub}, p.expectOp(")")
			}
			list, err := p.parseExprList()
			if err != nil {
				return nil, err
			}
			if len(list) > 1 {
				return &Row{Items: list}, p.expectOp(")")
			}
			return list[0], p.expectOp(")")
		}
	case tQuotedIdent:
		p.next()
		return p.columnRest(t.text)
	case tIdent:
		up := strings.ToUpper(t.text)
		switch up {
		case "NULL":
			p.next()
			return &Literal{nil}, nil
		case "TRUE":
			p.next()
			return &Literal{int64(1)}, nil
		case "FALSE":
			p.next()
			return &Literal{int64(0)}, nil
		case "CURRENT_TIMESTAMP", "CURRENT_DATE", "CURRENT_TIME":
			p.next()
			return &Func{Name: up}, nil
		case "NOT": // the operand of an operator that binds tighter: 1 = NOT 0
			return p.parseNot()
		case "CASE":
			p.next()
			return p.parseCase()
		case "EXISTS":
			p.next()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			sub, err := p.parseSelect()
			if err != nil {
				return nil, err
			}
			return &Exists{Select: sub}, p.expectOp(")")
		case "CAST":
			p.next()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectKw("AS"); err != nil {
				return nil, err
			}
			var typ []string
			for p.peek().kind == tIdent {
				typ = append(typ, p.next().text)
			}
			name, err := p.typeArgs(strings.Join(typ, " "))
			if err != nil {
				return nil, err
			}
			return &Func{Name: "CAST", Args: []Expr{e, &Literal{name}}}, p.expectOp(")")
		}
		call := p.peekAt(1).kind == tOp && p.peekAt(1).text == "("
		if reserved[up] && !(call && (up == "LEFT" || up == "LIKE")) {
			return nil, p.errf("unexpected keyword")
		}
		p.next()
		if call {
			p.next()
			return p.parseCall(up)
		}
		return p.columnRest(t.text)
	}
	return nil, p.errf("expected expression")
}

// parseCall parses the rest of a function call, after "name(".
func (p *parser) parseCall(name string) (Expr, error) {
	f := &Func{Name: name}
	var err error
	switch {
	case p.acceptOp("*"):
		f.Star = true
	case p.peek().kind == tOp && p.peek().text == ")":
	default:
		if p.acceptKw("DISTINCT") {
			f.Distinct = true
		} else if p.isOperatorKw("ALL") {
			p.next()
		}
		if f.Args, err = p.parseExprList(); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("ORDER", "BY") {
		if f.OrderBy, err = p.parseOrderItems(); err != nil {
			return nil, err
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	if p.isKw("FILTER") && p.peekAt(1).kind == tOp && p.peekAt(1).text == "(" {
		p.pos += 2
		if err := p.expectKw("WHERE"); err != nil {
			return nil, err
		}
		if f.Filter, err = p.parseExpr(); err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
	}
	return f, p.parseOver(f)
}

func (p *parser) columnRest(first string) (Expr, error) {
	if !p.acceptOp(".") {
		return &ColumnRef{Name: first}, nil
	}
	name, err := p.ident()
	if err != nil {
		return nil, err
	}
	if isSchema(first) && p.acceptOp(".") { // main.table.column
		first = name
		if name, err = p.ident(); err != nil {
			return nil, err
		}
	}
	return &ColumnRef{Table: first, Name: name}, nil
}

func (p *parser) parseCase() (Expr, error) {
	c := &Case{}
	var err error
	if !p.isKw("WHEN") {
		if c.Operand, err = p.parseExpr(); err != nil {
			return nil, err
		}
	}
	for p.acceptKw("WHEN") {
		var w When
		if w.Cond, err = p.parseExpr(); err != nil {
			return nil, err
		}
		if err := p.expectKw("THEN"); err != nil {
			return nil, err
		}
		if w.Result, err = p.parseExpr(); err != nil {
			return nil, err
		}
		c.Whens = append(c.Whens, w)
	}
	if len(c.Whens) == 0 {
		return nil, p.errf("CASE requires WHEN")
	}
	if p.acceptKw("ELSE") {
		if c.Else, err = p.parseExpr(); err != nil {
			return nil, err
		}
	}
	return c, p.expectKw("END")
}
