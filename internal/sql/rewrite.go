package sql

import "strings"

// Rewrite returns e with fn applied to every node, from the leaves up. Nodes
// are copied where something below them changed; e itself is not modified.
// Subqueries are not entered.
func Rewrite(e Expr, fn func(Expr) Expr) Expr {
	if e == nil {
		return nil
	}
	re := func(e Expr) Expr { return Rewrite(e, fn) }
	list := func(in []Expr) ([]Expr, bool) {
		var out []Expr
		for i, a := range in {
			b := re(a)
			if b != a && out == nil {
				out = append([]Expr(nil), in...)
			}
			if out != nil {
				out[i] = b
			}
		}
		if out == nil {
			return in, false
		}
		return out, true
	}
	order := func(in []OrderItem) ([]OrderItem, bool) {
		var out []OrderItem
		for i, o := range in {
			b := re(o.Expr)
			if b != o.Expr && out == nil {
				out = append([]OrderItem(nil), in...)
			}
			if out != nil {
				out[i].Expr = b
			}
		}
		if out == nil {
			return in, false
		}
		return out, true
	}
	switch x := e.(type) {
	case *Unary:
		if a := re(x.X); a != x.X {
			c := *x
			c.X, e = a, &c
		}
	case *Binary:
		if l, r := re(x.L), re(x.R); l != x.L || r != x.R {
			c := *x
			c.L, c.R, e = l, r, &c
		}
	case *Row:
		if items, changed := list(x.Items); changed {
			e = &Row{Items: items}
		}
	case *IsTrue:
		if a := re(x.X); a != x.X {
			c := *x
			c.X, e = a, &c
		}
	case *IsNull:
		if a := re(x.X); a != x.X {
			c := *x
			c.X, e = a, &c
		}
	case *Collate:
		if a := re(x.X); a != x.X {
			c := *x
			c.X, e = a, &c
		}
	case *In:
		a := re(x.X)
		if items, changed := list(x.List); changed || a != x.X {
			c := *x
			c.X, c.List, e = a, items, &c
		}
	case *Between:
		if a, lo, hi := re(x.X), re(x.Lo), re(x.Hi); a != x.X || lo != x.Lo || hi != x.Hi {
			c := *x
			c.X, c.Lo, c.Hi, e = a, lo, hi, &c
		}
	case *Like:
		if a, p, esc := re(x.X), re(x.Pattern), re(x.Escape); a != x.X || p != x.Pattern || esc != x.Escape {
			c := *x
			c.X, c.Pattern, c.Escape, e = a, p, esc, &c
		}
	case *Case:
		op, other := re(x.Operand), re(x.Else)
		changed := op != x.Operand || other != x.Else
		whens := append([]When(nil), x.Whens...)
		for i, w := range whens {
			whens[i] = When{Cond: re(w.Cond), Result: re(w.Result)}
			changed = changed || whens[i] != w
		}
		if changed {
			e = &Case{Operand: op, Whens: whens, Else: other}
		}
	case *Func:
		args, ch1 := list(x.Args)
		ord, ch2 := order(x.OrderBy)
		filter := re(x.Filter)
		over := x.Over
		if over != nil {
			part, ch3 := list(over.PartitionBy)
			by, ch4 := order(over.OrderBy)
			if ch3 || ch4 {
				w := *over
				w.PartitionBy, w.OrderBy, over = part, by, &w
			}
		}
		if ch1 || ch2 || filter != x.Filter || over != x.Over {
			c := *x
			c.Args, c.OrderBy, c.Filter, c.Over, e = args, ord, filter, over, &c
		}
	}
	return fn(e)
}

// Ident is an identifier in the text of a statement.
type Ident struct {
	Name       string
	Start, End int  // src[Start:End], with its quotes
	Call       bool // a parenthesis follows
}

// Idents returns the identifiers in src, keywords included.
func Idents(src string) ([]Ident, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	var out []Ident
	for i, t := range toks {
		id := Ident{Name: t.text, Start: t.pos, End: t.pos + len(t.text)}
		switch t.kind {
		case tIdent:
		case tQuotedIdent:
			end := src[t.pos]
			if end == '[' {
				id.End += 2
			} else {
				id.End += 2 + strings.Count(t.text, string(end)) // doubled quotes
			}
		default:
			continue
		}
		id.Call = i+1 < len(toks) && toks[i+1].kind == tOp && toks[i+1].text == "("
		out = append(out, id)
	}
	return out, nil
}
