package sql

import (
	"fmt"
	"strconv"
	"strings"
)

// Parse parses one or more ';'-separated statements and returns them with
// the number of '?' placeholders. Parameter indexes are numbered across the
// whole script.
func Parse(src string) ([]Stmt, int, error) {
	stmts, names, err := ParseNamed(src)
	return stmts, len(names), err
}

// ParseNamed is Parse that also returns, for every argument slot, the name
// of its placeholder ("" for positional ones).
func ParseNamed(src string) ([]Stmt, []string, error) {
	stmts, p, err := parseAll(src)
	if err != nil {
		return nil, nil, err
	}
	return stmts, p.names, nil
}

func parseAll(src string) ([]Stmt, *parser, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, nil, err
	}
	p := &parser{toks: toks, src: src}
	var stmts []Stmt
	for {
		for p.acceptOp(";") {
		}
		if p.peek().kind == tEOF {
			break
		}
		s, err := p.parseStmt()
		if err == nil {
			err = p.resolveWindows(nil)
		}
		if err != nil {
			return nil, nil, err
		}
		stmts = append(stmts, s)
		if !p.acceptOp(";") && p.peek().kind != tEOF {
			return nil, nil, p.errf("expected ';' or end of input")
		}
	}
	return stmts, p, nil
}

type parser struct {
	src   string
	toks  []token
	pos   int
	names []string // per argument slot: placeholder name or ""

	depth   int       // nesting of expressions and subqueries (maxDepth)
	winRefs []*Window // windows of the current SELECT that name another window
	unnamed int       // subqueries in FROM without an alias
}

// param assigns the argument slot of a placeholder token.
func (p *parser) param(t token) (*Param, error) {
	text := t.text
	if text == "?" {
		p.names = append(p.names, "")
		return &Param{Index: len(p.names) - 1}, nil
	}
	body := text[1:]
	if n, err := strconv.Atoi(body); err == nil && (text[0] == '?' || text[0] == '$') {
		if n < 1 || n > 1000 {
			return nil, &SyntaxError{t.pos, "parameter number out of range: " + text}
		}
		for len(p.names) < n {
			p.names = append(p.names, "")
		}
		return &Param{Index: n - 1}, nil
	}
	if text[0] == '?' {
		return nil, &SyntaxError{t.pos, "invalid parameter " + text}
	}
	for i, name := range p.names {
		if strings.EqualFold(name, body) {
			return &Param{Index: i, Name: body}, nil
		}
	}
	p.names = append(p.names, body)
	return &Param{Index: len(p.names) - 1, Name: body}, nil
}

// reserved words that cannot be used as bare aliases.
var reserved = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "GROUP": true, "HAVING": true, "ORDER": true,
	"LIMIT": true, "OFFSET": true, "JOIN": true, "LEFT": true, "INNER": true, "CROSS": true,
	"OUTER": true, "ON": true, "AND": true, "OR": true, "NOT": true, "AS": true, "SET": true,
	"VALUES": true, "UNION": true, "BY": true, "ASC": true, "DESC": true, "IS": true, "IN": true,
	"LIKE": true, "BETWEEN": true, "NULL": true, "CASE": true, "WHEN": true, "THEN": true,
	"ELSE": true, "END": true, "DISTINCT": true, "INTO": true, "RETURNING": true,
	"INTERSECT": true, "EXCEPT": true, "EXISTS": true, "COLLATE": true,
}

func (p *parser) peek() token { return p.toks[p.pos] }
func (p *parser) peekAt(n int) token {
	if p.pos+n < len(p.toks) {
		return p.toks[p.pos+n]
	}
	return p.toks[len(p.toks)-1]
}
func (p *parser) next() token {
	t := p.toks[p.pos]
	if t.kind != tEOF {
		p.pos++
	}
	return t
}

func (p *parser) errf(format string, args ...any) error {
	t := p.peek()
	near := t.text
	if t.kind == tEOF {
		near = "end of input"
	}
	return &SyntaxError{t.pos, fmt.Sprintf(format, args...) + fmt.Sprintf(" (near %q)", near)}
}

func (p *parser) isKw(kw string) bool {
	t := p.peek()
	return t.kind == tIdent && strings.EqualFold(t.text, kw)
}

func (p *parser) isKwAt(n int, kw string) bool {
	t := p.peekAt(n)
	return t.kind == tIdent && strings.EqualFold(t.text, kw)
}

func (p *parser) acceptKw(kws ...string) bool {
	for i, kw := range kws {
		if !p.isKwAt(i, kw) {
			return false
		}
	}
	p.pos += len(kws)
	return true
}

func (p *parser) expectKw(kws ...string) error {
	if !p.acceptKw(kws...) {
		return p.errf("expected %s", strings.Join(kws, " "))
	}
	return nil
}

func (p *parser) acceptOp(op string) bool {
	t := p.peek()
	if t.kind == tOp && t.text == op {
		p.pos++
		return true
	}
	return false
}

func (p *parser) expectOp(op string) error {
	if !p.acceptOp(op) {
		return p.errf("expected %q", op)
	}
	return nil
}

func (p *parser) ident() (string, error) {
	t := p.peek()
	if t.kind == tQuotedIdent || t.kind == tIdent && !reserved[strings.ToUpper(t.text)] {
		p.pos++
		return t.text, nil
	}
	return "", p.errf("expected identifier")
}

// tableName parses the name of a table, view, index or trigger, optionally
// qualified with "main." or "temp.", which is stored in schema.
func (p *parser) tableName(schema *string) (string, error) {
	*schema = p.schema()
	return p.ident()
}

// schema parses "main." or "temp." if it is there.
func (p *parser) schema() string {
	if t := p.peek(); (t.kind == tIdent || t.kind == tQuotedIdent) && isSchema(t.text) && p.isOpAt(1, ".") {
		p.pos += 2
		return strings.ToLower(t.text)
	}
	return ""
}

func isSchema(name string) bool {
	return strings.EqualFold(name, "main") || strings.EqualFold(name, "temp")
}

// parseOptions parses "(name = value, ...)": values are identifiers,
// strings or numbers.
func (p *parser) parseOptions() (map[string]string, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	opts := map[string]string{}
	for {
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp("="); err != nil {
			return nil, err
		}
		t := p.peek()
		switch t.kind {
		case tIdent, tQuotedIdent, tString, tNumber:
			p.pos++
		default:
			return nil, p.errf("expected an option value")
		}
		opts[strings.ToLower(name)] = t.text
		if !p.acceptOp(",") {
			break
		}
	}
	return opts, p.expectOp(")")
}

func (p *parser) parseStmt() (Stmt, error) {
	switch {
	case p.acceptKw("EXPLAIN"):
		analyze := p.acceptKw("ANALYZE")
		if !analyze {
			p.acceptKw("QUERY", "PLAN")
		}
		s, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		return &Explain{Stmt: s, Analyze: analyze}, nil
	case p.isKw("SELECT"), p.isKw("VALUES"):
		return p.parseSelect()
	case p.isKw("WITH"):
		return p.parseWithStmt()
	case p.acceptKw("INSERT"), p.isKw("REPLACE"):
		return p.parseInsert()
	case p.acceptKw("UPDATE"):
		return p.parseUpdate()
	case p.acceptKw("DELETE"):
		return p.parseDelete()
	case p.acceptKw("CREATE"):
		return p.parseCreate()
	case p.acceptKw("DROP"):
		return p.parseDrop()
	case p.acceptKw("ALTER"):
		return p.parseAlter()
	case p.acceptKw("BEGIN"):
		// Transactions take the write lock when they begin and do not block
		// readers, so the kinds do not differ.
		_ = p.acceptKw("DEFERRED") || p.acceptKw("IMMEDIATE") || p.acceptKw("EXCLUSIVE")
		p.acceptKw("TRANSACTION")
		return &Begin{}, nil
	case p.acceptKw("START", "TRANSACTION"):
		return &Begin{}, nil
	case p.acceptKw("SAVEPOINT"):
		name, err := p.ident()
		return &Savepoint{Name: name}, err
	case p.acceptKw("RELEASE"):
		p.acceptKw("SAVEPOINT")
		name, err := p.ident()
		return &Release{Name: name}, err
	case p.acceptKw("REINDEX"):
		st := &Reindex{}
		if t := p.peek(); t.kind == tIdent || t.kind == tQuotedIdent {
			var err error
			if st.Name, err = p.tableName(&st.Schema); err != nil {
				return nil, err
			}
		}
		return st, nil
	case p.acceptKw("TRUNCATE"): // DELETE without a condition
		p.acceptKw("TABLE")
		st := &Delete{}
		var err error
		st.Table, err = p.tableName(&st.Schema)
		return st, err
	case p.acceptKw("COMMIT"), p.acceptKw("END"):
		p.acceptKw("TRANSACTION")
		return &Commit{}, nil
	case p.acceptKw("VACUUM"):
		p.acceptKw("MAIN")
		st := &Vacuum{}
		if p.acceptKw("INTO") {
			var err error
			if st.Into, err = p.parseExpr(); err != nil {
				return nil, err
			}
		}
		return st, nil
	case p.acceptKw("PRAGMA"):
		schema := p.schema()
		t := p.next()
		if t.kind != tIdent && t.kind != tQuotedIdent {
			return nil, &SyntaxError{t.pos, "expected a pragma name"}
		}
		st := &Pragma{Schema: schema, Name: strings.ToLower(t.text)}
		switch {
		case p.acceptOp("="):
			// A bare word (ON, OFF, WAL) is the value as text.
			if a := p.peek(); a.kind == tIdent && (p.peekAt(1).kind == tEOF || p.peekAt(1).text == ";") {
				p.next()
				st.Value = &Literal{Value: a.text}
				break
			}
			v, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			st.Value = v
		case p.acceptOp("("):
			// The argument may be a bare name (a table): read it as one.
			if a := p.peek(); (a.kind == tIdent || a.kind == tQuotedIdent) && p.peekAt(1).text == ")" {
				p.next()
				st.Value = &Literal{Value: a.text}
			} else {
				v, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				st.Value = v
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			st.Call = true
		}
		return st, nil
	case p.acceptKw("ANALYZE"):
		st := &Analyze{}
		if t := p.peek(); t.kind == tIdent || t.kind == tQuotedIdent {
			var err error
			if st.Table, err = p.tableName(&st.Schema); err != nil {
				return nil, err
			}
		}
		return st, nil
	case p.acceptKw("ROLLBACK"):
		p.acceptKw("TRANSACTION")
		st := &Rollback{}
		if p.acceptKw("TO") {
			p.acceptKw("SAVEPOINT")
			var err error
			if st.To, err = p.ident(); err != nil {
				return nil, err
			}
		}
		return st, nil
	}
	return nil, p.errf("unknown statement")
}

func (p *parser) parseCreate() (Stmt, error) {
	temp := p.acceptKw("TEMP") || p.acceptKw("TEMPORARY")
	if p.acceptKw("TRIGGER") {
		return p.parseTrigger(temp)
	}
	if temp && !p.isKw("TABLE") && !p.isKw("VIEW") {
		return nil, p.errf("expected TABLE, VIEW or TRIGGER")
	}
	if p.acceptKw("CLOSURE") {
		cc := &CreateClosure{IfNotExists: p.acceptKw("IF", "NOT", "EXISTS")}
		var err error
		if cc.Name, err = p.ident(); err != nil {
			return nil, err
		}
		if !p.acceptKw("ON") {
			return nil, p.errf("expected ON table (child, parent)")
		}
		if cc.Table, err = p.ident(); err != nil {
			return nil, err
		}
		cols, err := p.parseColumnList()
		if err != nil {
			return nil, err
		}
		if len(cols) != 2 {
			return nil, p.errf("CREATE CLOSURE needs two columns: (child, parent)")
		}
		cc.Child, cc.Parent = cols[0], cols[1]
		return cc, nil
	}
	if p.acceptKw("TABLE") {
		ct := &CreateTable{Temp: temp}
		ct.IfNotExists = p.acceptKw("IF", "NOT", "EXISTS")
		var err error
		if ct.Name, err = p.tableName(&ct.Schema); err != nil {
			return nil, err
		}
		if p.acceptKw("AS") {
			ct.As, err = p.parseSelect()
			return ct, err
		}
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		for {
			if p.acceptKw("CONSTRAINT") {
				if _, err := p.ident(); err != nil {
					return nil, err
				}
			}
			if p.acceptKw("PRIMARY", "KEY") {
				if ct.PrimaryKey != nil {
					return nil, p.errf("more than one PRIMARY KEY constraint")
				}
				cols, err := p.parseColumnList()
				if err != nil {
					return nil, err
				}
				ct.PrimaryKey, ct.PrimaryKeyAt = cols, len(ct.Uniques)
				if ct.PrimaryKeyOr, err = p.parseConflictClause(); err != nil {
					return nil, err
				}
			} else if p.isKw("UNIQUE") && p.peekAt(1).kind == tOp && p.peekAt(1).text == "(" {
				p.next()
				cols, err := p.parseColumnList()
				if err != nil {
					return nil, err
				}
				or, err := p.parseConflictClause()
				if err != nil {
					return nil, err
				}
				ct.Uniques, ct.UniquesOr = append(ct.Uniques, cols), append(ct.UniquesOr, or)
			} else if p.acceptKw("CHECK") {
				e, err := p.parseParenExpr()
				if err != nil {
					return nil, err
				}
				ct.Checks = append(ct.Checks, e)
				if _, err := p.parseConflictClause(); err != nil { // without effect, as in SQLite
					return nil, err
				}
			} else if p.acceptKw("FOREIGN", "KEY") {
				cols, err := p.parseColumnList()
				if err != nil {
					return nil, err
				}
				if err := p.expectKw("REFERENCES"); err != nil {
					return nil, err
				}
				fk, err := p.parseReferences()
				if err != nil {
					return nil, err
				}
				fk.Columns = cols
				ct.ForeignKeys = append(ct.ForeignKeys, *fk)
			} else {
				cd, err := p.parseColumnDef()
				if err != nil {
					return nil, err
				}
				ct.Columns = append(ct.Columns, cd)
			}
			if !p.acceptOp(",") {
				break
			}
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		// SQLite's options: values are always checked against the column
		// types (STRICT), and every table is stored by rowid.
		for p.isKw("STRICT") || p.isKw("WITHOUT") && p.isKwAt(1, "ROWID") {
			if !p.acceptKw("STRICT") {
				p.pos += 2
			}
			if !p.acceptOp(",") {
				break
			}
		}
		if p.acceptKw("USING") {
			if ct.Using, err = p.ident(); err != nil {
				return nil, err
			}
			if p.acceptKw("WITH") {
				if ct.UsingOptions, err = p.parseOptions(); err != nil {
					return nil, err
				}
			}
		}
		return ct, nil
	}
	replace := p.acceptKw("OR", "REPLACE")
	if replace && !p.isKw("VIEW") {
		return nil, p.errf("expected VIEW")
	}
	if p.acceptKw("VIEW") {
		cv := &CreateView{Temp: temp, OrReplace: replace, IfNotExists: p.acceptKw("IF", "NOT", "EXISTS")}
		var err error
		if cv.Name, err = p.tableName(&cv.Schema); err != nil {
			return nil, err
		}
		if p.peek().kind == tOp && p.peek().text == "(" {
			if cv.Columns, err = p.parseColumnList(); err != nil {
				return nil, err
			}
		}
		if err := p.expectKw("AS"); err != nil {
			return nil, err
		}
		start := p.peek().pos
		if cv.Select, err = p.parseSelect(); err != nil {
			return nil, err
		}
		cv.SQL = strings.TrimSpace(p.src[start:p.peek().pos])
		return cv, nil
	}
	unique := p.acceptKw("UNIQUE")
	if p.acceptKw("INDEX") {
		ci := &CreateIndex{Unique: unique}
		ci.IfNotExists = p.acceptKw("IF", "NOT", "EXISTS")
		var err error
		if ci.Name, err = p.tableName(&ci.Schema); err != nil {
			return nil, err
		}
		if err := p.expectKw("ON"); err != nil {
			return nil, err
		}
		if ci.Table, err = p.tableName(&ci.TableSchema); err != nil {
			return nil, err
		}
		if ci.Columns, ci.Exprs, err = p.parseIndexParts(); err != nil {
			return nil, err
		}
		if p.acceptKw("WHERE") {
			if ci.Where, err = p.parseExpr(); err != nil {
				return nil, err
			}
		}
		return ci, nil
	}
	return nil, p.errf("expected TABLE or INDEX")
}

// parseConflictClause parses the optional ON CONFLICT clause of a constraint.
func (p *parser) parseConflictClause() (string, error) {
	if !p.acceptKw("ON", "CONFLICT") {
		return "", nil
	}
	return p.parseConflictAction()
}

func (p *parser) parseConflictAction() (string, error) {
	for _, action := range []string{"IGNORE", "REPLACE", "ABORT", "FAIL", "ROLLBACK"} {
		if p.acceptKw(action) {
			return action, nil
		}
	}
	return "", p.errf("expected ROLLBACK, ABORT, FAIL, IGNORE or REPLACE")
}

// parseColumnList parses "(a [ASC|DESC], b, ...)". Sort directions are
// accepted for compatibility and ignored.
func (p *parser) parseColumnList() ([]string, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	var cols []string
	for {
		c, err := p.ident()
		if err != nil {
			return nil, err
		}
		cols = append(cols, c)
		if !p.acceptKw("ASC") {
			p.acceptKw("DESC")
		}
		if !p.acceptOp(",") {
			break
		}
	}
	return cols, p.expectOp(")")
}

// parseIndexParts parses the key of CREATE INDEX: "(part [ASC|DESC], ...)"
// where a part is a column name or an expression. exprs is nil when every
// part is a column.
func (p *parser) parseIndexParts() (cols []string, exprs []Expr, err error) {
	if err := p.expectOp("("); err != nil {
		return nil, nil, err
	}
	anyExpr := false
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, nil, err
		}
		switch x := e.(type) {
		case *ColumnRef:
			if x.Table != "" {
				return nil, nil, p.errf("an index column cannot be qualified with a table name")
			}
			cols, exprs = append(cols, x.Name), append(exprs, nil)
		default:
			cols, exprs = append(cols, ""), append(exprs, e)
			anyExpr = true
		}
		if !p.acceptKw("ASC") {
			p.acceptKw("DESC")
		}
		if !p.acceptOp(",") {
			break
		}
	}
	if !anyExpr {
		exprs = nil
	}
	return cols, exprs, p.expectOp(")")
}

func (p *parser) parseColumnDef() (ColumnDef, error) {
	var cd ColumnDef
	var err error
	if cd.Name, err = p.ident(); err != nil {
		return cd, err
	}
	// Type name: one or more identifiers, optionally followed by (n[,m]).
	var typ []string
	for p.peek().kind == tIdent && !isConstraintKw(p.peek().text) {
		if p.isKw("AS") && p.peekAt(1).text == "(" { // generated column without a type
			break
		}
		typ = append(typ, p.next().text)
	}
	size := ""
	if len(typ) > 0 && p.acceptOp("(") {
		var parts []string
		for !p.acceptOp(")") {
			t := p.next()
			if t.kind == tEOF {
				return cd, p.errf("unterminated type")
			}
			if t.text != "," {
				parts = append(parts, t.text)
			}
		}
		size = "(" + strings.Join(parts, ",") + ")"
	}
	cd.Type = strings.ToUpper(strings.Join(typ, " ")) + size
	for {
		if p.acceptKw("CONSTRAINT") { // CONSTRAINT name in front of a constraint
			if _, err := p.ident(); err != nil {
				return cd, err
			}
		}
		switch {
		case p.acceptKw("PRIMARY", "KEY"):
			cd.PrimaryKey = true
			p.acceptKw("ASC")
			p.acceptKw("DESC")
			if cd.PrimaryKeyOr, err = p.parseConflictClause(); err != nil {
				return cd, err
			}
			if p.acceptKw("AUTOINCREMENT") || p.acceptKw("AUTO_INCREMENT") {
				cd.AutoIncrement = true
			}
		case p.acceptKw("AUTOINCREMENT"), p.acceptKw("AUTO_INCREMENT"):
			cd.AutoIncrement = true
		case p.acceptKw("NOT", "NULL"):
			cd.NotNull = true
			if cd.NotNullOr, err = p.parseConflictClause(); err != nil {
				return cd, err
			}
		case p.acceptKw("NULL"):
			if _, err := p.parseConflictClause(); err != nil {
				return cd, err
			}
		case p.acceptKw("UNIQUE"):
			cd.Unique = true
			if cd.UniqueOr, err = p.parseConflictClause(); err != nil {
				return cd, err
			}
		case p.acceptKw("COLLATE"):
			name, err := p.collationName()
			if err != nil {
				return cd, err
			}
			cd.Collate = name
		case p.acceptKw("CHECK"):
			e, err := p.parseParenExpr()
			if err != nil {
				return cd, err
			}
			cd.Check = e
		case p.acceptKw("REFERENCES"):
			fk, err := p.parseReferences()
			if err != nil {
				return cd, err
			}
			cd.References = fk
		case p.isKw("AS") && p.peekAt(1).text == "(", p.isKw("GENERATED"):
			if p.acceptKw("GENERATED") {
				if err := p.expectKw("ALWAYS"); err != nil {
					return cd, err
				}
			}
			if err := p.expectKw("AS"); err != nil {
				return cd, err
			}
			if cd.Generated != nil {
				return cd, p.errf("column %s is generated twice", cd.Name)
			}
			e, err := p.parseParenExpr()
			if err != nil {
				return cd, err
			}
			cd.Generated = e
			// Both kinds are computed when the row is written and stored.
			if !p.acceptKw("STORED") {
				p.acceptKw("VIRTUAL")
			}
		case p.acceptKw("DEFAULT"):
			if p.acceptOp("(") {
				e, err := p.parseExpr()
				if err != nil {
					return cd, err
				}
				if err := p.expectOp(")"); err != nil {
					return cd, err
				}
				cd.Default = e
			} else {
				e, err := p.parseUnary()
				if err != nil {
					return cd, err
				}
				cd.Default = e
			}
		default:
			return cd, nil
		}
	}
}

func isConstraintKw(s string) bool {
	switch strings.ToUpper(s) {
	case "PRIMARY", "NOT", "NULL", "UNIQUE", "DEFAULT", "AUTOINCREMENT", "AUTO_INCREMENT", "CONSTRAINT", "CHECK", "REFERENCES", "COLLATE", "GENERATED":
		return true
	}
	return false
}

func (p *parser) parseDrop() (Stmt, error) {
	if p.acceptKw("TABLE") {
		d := &DropTable{IfExists: p.acceptKw("IF", "EXISTS")}
		var err error
		d.Name, err = p.tableName(&d.Schema)
		return d, err
	}
	if p.acceptKw("INDEX") {
		d := &DropIndex{IfExists: p.acceptKw("IF", "EXISTS")}
		var err error
		d.Name, err = p.tableName(&d.Schema)
		return d, err
	}
	if p.acceptKw("VIEW") {
		d := &DropView{IfExists: p.acceptKw("IF", "EXISTS")}
		var err error
		d.Name, err = p.tableName(&d.Schema)
		return d, err
	}
	if p.acceptKw("TRIGGER") {
		d := &DropTrigger{IfExists: p.acceptKw("IF", "EXISTS")}
		var err error
		d.Name, err = p.tableName(&d.Schema)
		return d, err
	}
	if p.acceptKw("CLOSURE") {
		d := &DropClosure{IfExists: p.acceptKw("IF", "EXISTS")}
		var err error
		d.Name, err = p.ident()
		return d, err
	}
	return nil, p.errf("expected TABLE, INDEX, VIEW, TRIGGER or CLOSURE")
}

// parseParenExpr parses "( expr )".
func (p *parser) parseParenExpr() (Expr, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	return e, p.expectOp(")")
}

// parseReferences parses "table [(cols)] [ON DELETE action] [ON UPDATE
// action]" after REFERENCES.
func (p *parser) parseReferences() (*ForeignKey, error) {
	fk := &ForeignKey{}
	var err error
	p.schema() // it is always the one of the table
	if fk.RefTable, err = p.ident(); err != nil {
		return nil, err
	}
	if p.peek().kind == tOp && p.peek().text == "(" {
		if fk.RefColumns, err = p.parseColumnList(); err != nil {
			return nil, err
		}
	}
	for {
		// NOT DEFERRABLE, DEFERRABLE and INITIALLY IMMEDIATE are the default.
		if p.acceptKw("NOT", "DEFERRABLE") {
			if p.acceptKw("INITIALLY") && !p.acceptKw("DEFERRED") {
				if err := p.expectKw("IMMEDIATE"); err != nil {
					return nil, err
				}
			}
			continue
		}
		if p.acceptKw("DEFERRABLE") {
			if p.acceptKw("INITIALLY") {
				if fk.Deferred = p.acceptKw("DEFERRED"); !fk.Deferred {
					if err := p.expectKw("IMMEDIATE"); err != nil {
						return nil, err
					}
				}
			}
			continue
		}
		if p.acceptKw("MATCH") { // accepted and ignored, as in SQLite
			if _, err := p.ident(); err != nil {
				return nil, err
			}
			continue
		}
		if !p.acceptKw("ON") {
			return fk, nil
		}
		var target *string
		switch {
		case p.acceptKw("DELETE"):
			target = &fk.OnDelete
		case p.acceptKw("UPDATE"):
			target = &fk.OnUpdate
		default:
			return nil, p.errf("expected DELETE or UPDATE")
		}
		switch {
		case p.acceptKw("CASCADE"):
			*target = "CASCADE"
		case p.acceptKw("RESTRICT"):
			*target = "RESTRICT"
		case p.acceptKw("NO", "ACTION"):
			*target = "NO ACTION"
		case p.acceptKw("SET", "NULL"):
			*target = "SET NULL"
		case p.acceptKw("SET", "DEFAULT"):
			*target = "SET DEFAULT"
		default:
			return nil, p.errf("expected CASCADE, RESTRICT, NO ACTION, SET NULL or SET DEFAULT")
		}
	}
}

func (p *parser) parseAlter() (Stmt, error) {
	if err := p.expectKw("TABLE"); err != nil {
		return nil, err
	}
	var schema string
	name, err := p.tableName(&schema)
	if err != nil {
		return nil, err
	}
	switch {
	case p.acceptKw("ALTER"):
		return p.parseAlterColumn(schema, name)
	case p.acceptKw("ADD"):
		p.acceptKw("COLUMN")
		cd, err := p.parseColumnDef()
		if err != nil {
			return nil, err
		}
		return &AlterTableAddColumn{Schema: schema, Table: name, Column: cd}, nil
	case p.acceptKw("DROP"):
		p.acceptKw("COLUMN")
		col, err := p.ident()
		return &AlterTableDropColumn{Schema: schema, Table: name, Column: col}, err
	case p.acceptKw("RENAME"):
		if p.acceptKw("TO") {
			n, err := p.ident()
			return &AlterTableRename{Schema: schema, Table: name, NewName: n}, err
		}
		p.acceptKw("COLUMN")
		old, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("TO"); err != nil {
			return nil, err
		}
		n, err := p.ident()
		return &AlterTableRenameColumn{Schema: schema, Table: name, Old: old, New: n}, err
	}
	return nil, p.errf("expected ADD, ALTER, DROP or RENAME")
}

// parseAlterColumn parses [COLUMN] c {SET | DROP} {NOT NULL | DEFAULT}.
func (p *parser) parseAlterColumn(schema, table string) (Stmt, error) {
	p.acceptKw("COLUMN")
	st := &AlterTableAlterColumn{Schema: schema, Table: table}
	var err error
	if st.Column, err = p.ident(); err != nil {
		return nil, err
	}
	switch {
	case p.acceptKw("SET", "NOT", "NULL"):
		st.Action = "SET NOT NULL"
	case p.acceptKw("DROP", "NOT", "NULL"):
		st.Action = "DROP NOT NULL"
	case p.acceptKw("SET", "DEFAULT"):
		st.Action = "SET DEFAULT"
		st.Value, err = p.parseUnary()
	case p.acceptKw("DROP", "DEFAULT"):
		st.Action = "DROP DEFAULT"
	default:
		return nil, p.errf("expected SET or DROP and NOT NULL or DEFAULT")
	}
	return st, err
}

func (p *parser) parseInsert() (Stmt, error) {
	ins := &Insert{}
	var err error
	if p.acceptKw("REPLACE") { // REPLACE INTO
		ins.Or = "REPLACE"
	} else if ins.Or, err = p.parseOrClause(); err != nil {
		return nil, err
	}
	if err := p.expectKw("INTO"); err != nil {
		return nil, err
	}
	if ins.Table, err = p.tableName(&ins.Schema); err != nil {
		return nil, err
	}
	if p.acceptKw("AS") {
		if ins.Alias, err = p.ident(); err != nil {
			return nil, err
		}
	}
	if p.isOpAt(0, "(") {
		if ins.Columns, err = p.parseColumnList(); err != nil {
			return nil, err
		}
	}
	switch {
	case p.acceptKw("DEFAULT", "VALUES"):
		ins.DefaultValues = true
	case p.acceptKw("VALUES"):
		if ins.Rows, err = p.parseValueRows(); err != nil {
			return nil, err
		}
	case p.isSelectStart():
		if ins.Select, err = p.parseSelect(); err != nil {
			return nil, err
		}
	default:
		return nil, p.errf("expected VALUES, SELECT or DEFAULT VALUES")
	}
	for next := &ins.OnConflict; p.acceptKw("ON", "CONFLICT"); next = &(*next).Next {
		if *next, err = p.parseOnConflict(); err != nil {
			return nil, err
		}
		if (*next).Target == nil && p.isKw("ON") {
			return nil, p.errf("only the last ON CONFLICT clause may omit the conflict target")
		}
	}
	ins.Returning, err = p.parseReturning()
	return ins, err
}

// parseOrClause parses OR IGNORE, OR REPLACE etc. of INSERT and UPDATE.
func (p *parser) parseOrClause() (string, error) {
	if !p.acceptKw("OR") {
		return "", nil
	}
	return p.parseConflictAction()
}

// parseOnConflict parses the rest of an ON CONFLICT clause.
func (p *parser) parseOnConflict() (*OnConflict, error) {
	oc := &OnConflict{}
	var err error
	if p.isOpAt(0, "(") {
		if oc.Target, oc.TargetExprs, err = p.parseIndexParts(); err != nil {
			return nil, err
		}
		if p.acceptKw("WHERE") {
			if oc.TargetWhere, err = p.parseExpr(); err != nil {
				return nil, err
			}
		}
	}
	if err := p.expectKw("DO"); err != nil {
		return nil, err
	}
	if p.acceptKw("NOTHING") {
		oc.DoNothing = true
		return oc, nil
	}
	if err := p.expectKw("UPDATE", "SET"); err != nil {
		return nil, err
	}
	if oc.Sets, err = p.parseAssignments(); err != nil {
		return nil, err
	}
	if p.acceptKw("WHERE") {
		oc.Where, err = p.parseExpr()
	}
	return oc, err
}

// parseAssignments parses "a = expr, (b, c) = (row or subquery), ...".
func (p *parser) parseAssignments() ([]Assignment, error) {
	var sets []Assignment
	for {
		if p.isOpAt(0, "(") {
			cols, err := p.parseColumnList()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp("="); err != nil {
				return nil, err
			}
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			items := RowItems(e, len(cols))
			if items == nil {
				return nil, p.errf("%d columns need a row value of %d items", len(cols), len(cols))
			}
			for i, c := range cols {
				sets = append(sets, Assignment{c, items[i]})
			}
		} else {
			col, err := p.ident()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp("="); err != nil {
				return nil, err
			}
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			sets = append(sets, Assignment{col, e})
		}
		if !p.acceptOp(",") {
			return sets, nil
		}
	}
}

// RowItems returns the n parts of a row value: the items of a Row, or the
// columns of a subquery. It is nil if e is not a row value of n items.
func RowItems(e Expr, n int) []Expr {
	switch x := e.(type) {
	case *Row:
		if len(x.Items) == n {
			return x.Items
		}
	case *Subquery:
		if x.Cols > 0 {
			break
		}
		items := make([]Expr, n)
		for i := range items {
			items[i] = &Subquery{Select: x.Select, Cols: n, Col: i}
		}
		return items
	}
	if n == 1 {
		return []Expr{e}
	}
	return nil
}

func (p *parser) parseUpdate() (Stmt, error) {
	up := &Update{}
	var err error
	if up.Or, err = p.parseOrClause(); err != nil {
		return nil, err
	}
	if up.Table, up.Alias, err = p.parseTarget(&up.Schema); err != nil {
		return nil, err
	}
	if err := p.expectKw("SET"); err != nil {
		return nil, err
	}
	if up.Sets, err = p.parseAssignments(); err != nil {
		return nil, err
	}
	if p.acceptKw("FROM") {
		if up.From, up.Joins, err = p.parseFrom(); err != nil {
			return nil, err
		}
	}
	if p.acceptKw("WHERE") {
		if up.Where, err = p.parseExpr(); err != nil {
			return nil, err
		}
	}
	return up, p.parseDMLTail(&up.Returning, &up.OrderBy, &up.Limit, &up.Offset)
}

// parseTarget parses the table of UPDATE and DELETE: name [[AS] alias].
// An index hint is accepted and ignored.
func (p *parser) parseTarget(schema *string) (name, alias string, err error) {
	if name, err = p.tableName(schema); err != nil {
		return "", "", err
	}
	if alias, err = p.alias(); err != nil {
		return "", "", err
	}
	var hint string
	var not bool
	return name, alias, p.parseIndexHint(&hint, &not)
}

// parseDMLTail parses [RETURNING ...] [ORDER BY ...] [LIMIT ...], with
// RETURNING on either side.
func (p *parser) parseDMLTail(ret *[]SelectItem, order *[]OrderItem, limit, offset *Expr) error {
	var err error
	if *ret, err = p.parseReturning(); err != nil {
		return err
	}
	if err = p.parseOrderLimit(order, limit, offset); err != nil {
		return err
	}
	if *order != nil && *limit == nil {
		return p.errf("ORDER BY without LIMIT")
	}
	if *ret == nil {
		*ret, err = p.parseReturning()
	}
	return err
}

func (p *parser) parseDelete() (Stmt, error) {
	if err := p.expectKw("FROM"); err != nil {
		return nil, err
	}
	d := &Delete{}
	var err error
	if d.Table, d.Alias, err = p.parseTarget(&d.Schema); err != nil {
		return nil, err
	}
	if p.acceptKw("WHERE") {
		if d.Where, err = p.parseExpr(); err != nil {
			return nil, err
		}
	}
	return d, p.parseDMLTail(&d.Returning, &d.OrderBy, &d.Limit, &d.Offset)
}

// parseTrigger parses the rest of CREATE TRIGGER (start: offset of CREATE).
func (p *parser) parseTrigger(temp bool) (Stmt, error) {
	ct := &CreateTrigger{Temp: temp, IfNotExists: p.acceptKw("IF", "NOT", "EXISTS"), Timing: "BEFORE"}
	var err error
	ct.Schema = p.schema()
	start := p.peek().pos
	if ct.Name, err = p.ident(); err != nil {
		return nil, err
	}
	switch {
	case p.acceptKw("BEFORE"):
	case p.acceptKw("AFTER"):
		ct.Timing = "AFTER"
	case p.acceptKw("INSTEAD", "OF"):
		ct.Timing = "INSTEAD OF"
	}
	switch {
	case p.acceptKw("INSERT"):
		ct.Event = "INSERT"
	case p.acceptKw("DELETE"):
		ct.Event = "DELETE"
	case p.acceptKw("UPDATE"):
		ct.Event = "UPDATE"
		if p.acceptKw("OF") {
			for {
				c, err := p.ident()
				if err != nil {
					return nil, err
				}
				ct.Columns = append(ct.Columns, c)
				if !p.acceptOp(",") {
					break
				}
			}
		}
	default:
		return nil, p.errf("expected INSERT, UPDATE or DELETE")
	}
	if err := p.expectKw("ON"); err != nil {
		return nil, err
	}
	ct.TableSchema = p.schema()
	ct.TablePos = p.peek().pos - start + len("CREATE TRIGGER ")
	if ct.Table, err = p.ident(); err != nil {
		return nil, err
	}
	p.acceptKw("FOR", "EACH", "ROW")
	if p.acceptKw("WHEN") {
		if ct.When, err = p.parseExpr(); err != nil {
			return nil, err
		}
	}
	if err := p.expectKw("BEGIN"); err != nil {
		return nil, err
	}
	for {
		for p.acceptOp(";") {
		}
		if p.isKw("END") {
			end := p.next()
			ct.SQL = "CREATE TRIGGER " + strings.TrimSpace(p.src[start:end.pos+len(end.text)])
			break
		}
		if p.peek().kind == tEOF {
			return nil, p.errf("expected END")
		}
		st, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		switch st.(type) {
		case *Insert, *Update, *Delete, *Select:
		default:
			return nil, p.errf("a trigger body may only contain INSERT, UPDATE, DELETE and SELECT")
		}
		ct.Body = append(ct.Body, st)
		if !p.isKw("END") {
			if err := p.expectOp(";"); err != nil {
				return nil, err
			}
		}
	}
	if len(ct.Body) == 0 {
		return nil, p.errf("empty trigger body")
	}
	return ct, nil
}
