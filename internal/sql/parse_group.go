package sql

import "strings"

// maxGroupSets bounds the groupings of a GROUP BY clause.
const maxGroupSets = 4096

// groupTerms is a part of a GROUP BY clause: the groupings it stands for.
type groupTerms [][]int

// cross combines the parts of a list: each grouping of one with each of the
// other.
func (p *parser) cross(a, b groupTerms) (groupTerms, error) {
	if len(a)*len(b) > maxGroupSets {
		return nil, p.errf("too many grouping sets")
	}
	var out groupTerms
	for _, x := range a {
		for _, y := range b {
			out = append(out, append(append([]int{}, x...), y...))
		}
	}
	return out, nil
}

// parseGroupBy parses the terms of a GROUP BY clause. sets is nil if there
// is just one grouping, by all of them.
func (p *parser) parseGroupBy() (exprs []Expr, sets [][]int, err error) {
	total, plain := groupTerms{{}}, true
	for {
		var t groupTerms
		if t, err = p.groupElement(&exprs, &plain); err == nil {
			total, err = p.cross(total, t)
		}
		if err != nil {
			return nil, nil, err
		}
		if !p.acceptOp(",") {
			break
		}
	}
	if p.isKw("WITH") && (p.isKwAt(1, "ROLLUP") || p.isKwAt(1, "CUBE")) { // MySQL
		if !plain {
			return nil, nil, p.errf("WITH ROLLUP cannot follow ROLLUP, CUBE or GROUPING SETS")
		}
		p.next()
		cube := strings.EqualFold(p.next().text, "CUBE")
		parts := make(groupTerms, len(exprs))
		for i := range parts {
			parts[i] = []int{i}
		}
		total, plain = parts.rollup(), false
		if cube {
			if total, err = p.cube(parts); err != nil {
				return nil, nil, err
			}
		}
	}
	if plain {
		return exprs, nil, nil
	}
	return exprs, total, nil
}

// rollup returns the groupings by all parts, all but the last, ..., none.
func (t groupTerms) rollup() groupTerms {
	var out groupTerms
	for n := len(t); n >= 0; n-- {
		set := []int{}
		for _, part := range t[:n] {
			set = append(set, part...)
		}
		out = append(out, set)
	}
	return out
}

// cube returns the groupings by every subset of the parts.
func (p *parser) cube(t groupTerms) (groupTerms, error) {
	if len(t) > 12 {
		return nil, p.errf("too many grouping sets")
	}
	var out groupTerms
	for skip := 0; skip < 1<<len(t); skip++ {
		set := []int{}
		for i, part := range t {
			if skip&(1<<(len(t)-1-i)) == 0 {
				set = append(set, part...)
			}
		}
		out = append(out, set)
	}
	return out, nil
}

// groupElement parses one element of a GROUP BY list: an expression,
// (a, b, ...), (), ROLLUP (...), CUBE (...) or GROUPING SETS (...).
func (p *parser) groupElement(exprs *[]Expr, plain *bool) (groupTerms, error) {
	// list parses "elem, ... )" and returns what fn makes of the elements.
	list := func(fn func(t groupTerms)) error {
		for {
			t, err := p.groupElement(exprs, plain)
			if err != nil {
				return err
			}
			fn(t)
			if !p.acceptOp(",") {
				return p.expectOp(")")
			}
		}
	}
	rollup := p.isKw("ROLLUP")
	switch {
	case (rollup || p.isKw("CUBE")) && p.isOpAt(1, "("):
		p.next()
		p.next()
		*plain = false
		var parts groupTerms
		nested := false
		err := list(func(t groupTerms) {
			nested = nested || len(t) != 1
			parts = append(parts, t[0])
		})
		switch {
		case err != nil:
			return nil, err
		case nested:
			return nil, p.errf("ROLLUP and CUBE can only contain expressions and lists of them")
		case rollup:
			if len(parts) >= maxGroupSets {
				return nil, p.errf("too many grouping sets")
			}
			return parts.rollup(), nil
		}
		return p.cube(parts)
	case p.isKw("GROUPING") && p.isKwAt(1, "SETS") && p.isOpAt(2, "("):
		p.next()
		p.next()
		p.next()
		*plain = false
		var out groupTerms
		if err := list(func(t groupTerms) { out = append(out, t...) }); err != nil {
			return nil, err
		}
		if len(out) > maxGroupSets {
			return nil, p.errf("too many grouping sets")
		}
		return out, nil
	case p.isOpAt(0, "(") && p.isOpAt(1, ")"):
		p.next()
		p.next()
		*plain = false
		return groupTerms{{}}, nil
	}
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	items := []Expr{e}
	if row, ok := e.(*Row); ok {
		items = row.Items
	}
	set := []int{}
	for _, it := range items {
		set = append(set, len(*exprs))
		*exprs = append(*exprs, it)
	}
	return groupTerms{set}, nil
}
