package sql

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// FormatExpr renders an expression back to SQL text. It is used for result
// column names and for persisting DEFAULT expressions.
func FormatExpr(e Expr) string {
	var sb fmtBuf
	formatExpr(&sb, e)
	return sb.String()
}

// FormatExprCols is FormatExpr with every column reference rendered by
// col (which returns the SQL text to use for it).
func FormatExprCols(e Expr, col func(*ColumnRef) string) string {
	sb := fmtBuf{col: col}
	formatExpr(&sb, e)
	return sb.String()
}

// fmtBuf is the output of formatExpr.
type fmtBuf struct {
	strings.Builder
	col func(*ColumnRef) string // nil: [table.]name
}

// formatOperand writes e as the operand of an operator, in parentheses
// unless it is self-contained. The text is stored in the catalog (defaults,
// CHECK, index expressions), so it must read back as the same expression.
func formatOperand(sb *fmtBuf, e Expr) {
	paren := false
	switch x := e.(type) {
	case *Unary, *IsNull, *IsTrue, *In, *Between, *Like, *Collate:
		paren = true
	case *Literal:
		switch v := x.Value.(type) {
		case int64:
			paren = v < 0
		case float64:
			paren = v < 0 || math.Signbit(v)
		}
	}
	if paren {
		sb.WriteString("(")
	}
	formatExpr(sb, e)
	if paren {
		sb.WriteString(")")
	}
}

func formatList(sb *fmtBuf, list []Expr) {
	for i, a := range list {
		if i > 0 {
			sb.WriteString(", ")
		}
		formatExpr(sb, a)
	}
}

func formatOrder(sb *fmtBuf, items []OrderItem) {
	sb.WriteString("ORDER BY ")
	for i, o := range items {
		if i > 0 {
			sb.WriteString(", ")
		}
		formatExpr(sb, o.Expr)
		if o.Desc {
			sb.WriteString(" DESC")
		}
		if o.NullsFlip {
			if o.Desc {
				sb.WriteString(" NULLS FIRST")
			} else {
				sb.WriteString(" NULLS LAST")
			}
		}
	}
}

func formatExpr(sb *fmtBuf, e Expr) {
	not := func(b bool, s string) {
		if b {
			sb.WriteString(" NOT")
		}
		sb.WriteString(s)
	}
	switch x := e.(type) {
	case *Literal:
		switch v := x.Value.(type) {
		case nil:
			sb.WriteString("NULL")
		case int64:
			sb.WriteString(strconv.FormatInt(v, 10))
		case float64:
			if math.IsInf(v, 0) {
				if v < 0 {
					sb.WriteString("-")
				}
				sb.WriteString("9e999")
				return
			}
			s := strconv.FormatFloat(v, 'g', -1, 64)
			if !strings.ContainsAny(s, ".eEn") { // keep it a REAL literal
				s += ".0"
			}
			sb.WriteString(s)
		case string:
			sb.WriteString("'" + strings.ReplaceAll(v, "'", "''") + "'")
		case []byte:
			fmt.Fprintf(sb, "x'%x'", v)
		}
	case *Param:
		if x.Name != "" {
			sb.WriteString(":" + x.Name)
		} else {
			fmt.Fprintf(sb, "?%d", x.Index+1)
		}
	case *ColumnRef:
		if sb.col != nil {
			sb.WriteString(sb.col(x))
			return
		}
		if x.Table != "" {
			sb.WriteString(QuoteIdent(x.Table) + ".")
		}
		sb.WriteString(QuoteIdent(x.Name))
	case *Unary:
		if x.Op == "NOT" {
			sb.WriteString("NOT ")
		} else {
			sb.WriteString(x.Op)
		}
		formatOperand(sb, x.X)
	case *Binary:
		sb.WriteString("(")
		formatOperand(sb, x.L)
		sb.WriteString(" " + x.Op + " ")
		formatOperand(sb, x.R)
		sb.WriteString(")")
	case *Row:
		sb.WriteString("(")
		formatList(sb, x.Items)
		sb.WriteString(")")
	case *IsNull:
		formatOperand(sb, x.X)
		if x.Not {
			sb.WriteString(" IS NOT NULL")
		} else {
			sb.WriteString(" IS NULL")
		}
	case *IsTrue:
		formatOperand(sb, x.X)
		sb.WriteString(" IS")
		not(x.Not, " "+strings.ToUpper(strconv.FormatBool(x.Want)))
	case *In:
		formatOperand(sb, x.X)
		if x.Op != "" {
			q := " ANY (SELECT ...)"
			if x.All {
				q = " ALL (SELECT ...)"
			}
			sb.WriteString(" " + x.Op + q)
			break
		}
		not(x.Not, " IN (")
		if x.Sub != nil {
			sb.WriteString("SELECT ...")
		}
		formatList(sb, x.List)
		sb.WriteString(")")
	case *Between:
		formatOperand(sb, x.X)
		not(x.Not, " BETWEEN ")
		formatOperand(sb, x.Lo)
		sb.WriteString(" AND ")
		formatOperand(sb, x.Hi)
	case *Like:
		formatOperand(sb, x.X)
		not(x.Not, " "+x.Op+" ")
		formatOperand(sb, x.Pattern)
		if x.Escape != nil {
			sb.WriteString(" ESCAPE ")
			formatOperand(sb, x.Escape)
		}
	case *Func:
		formatFunc(sb, x)
	case *Collate:
		formatOperand(sb, x.X)
		sb.WriteString(" COLLATE " + x.Name)
	case *Subquery:
		sb.WriteString("(SELECT ...)")
	case *Exists:
		if x.Not {
			sb.WriteString("NOT ")
		}
		sb.WriteString("EXISTS (SELECT ...)")
	case *Case:
		sb.WriteString("CASE")
		if x.Operand != nil {
			sb.WriteString(" ")
			formatExpr(sb, x.Operand)
		}
		for _, w := range x.Whens {
			sb.WriteString(" WHEN ")
			formatExpr(sb, w.Cond)
			sb.WriteString(" THEN ")
			formatExpr(sb, w.Result)
		}
		if x.Else != nil {
			sb.WriteString(" ELSE ")
			formatExpr(sb, x.Else)
		}
		sb.WriteString(" END")
	default:
		fmt.Fprintf(sb, "%T", e)
	}
}

func formatFunc(sb *fmtBuf, x *Func) {
	switch x.Name {
	case "CURRENT_TIMESTAMP", "CURRENT_DATE", "CURRENT_TIME":
		sb.WriteString(x.Name)
		return
	case "CAST":
		sb.WriteString("CAST(")
		formatExpr(sb, x.Args[0])
		sb.WriteString(" AS " + x.Args[1].(*Literal).Value.(string) + ")")
		return
	}
	sb.WriteString(x.Name + "(")
	if x.Star {
		sb.WriteString("*")
	}
	if x.Distinct {
		sb.WriteString("DISTINCT ")
	}
	formatList(sb, x.Args)
	if len(x.OrderBy) > 0 {
		sb.WriteString(" ")
		formatOrder(sb, x.OrderBy)
	}
	sb.WriteString(")")
	if x.Filter != nil {
		sb.WriteString(" FILTER (WHERE ")
		formatExpr(sb, x.Filter)
		sb.WriteString(")")
	}
	if x.Over == nil {
		return
	}
	sb.WriteString(" OVER (")
	sep := ""
	if len(x.Over.PartitionBy) > 0 {
		sb.WriteString("PARTITION BY ")
		formatList(sb, x.Over.PartitionBy)
		sep = " "
	}
	if len(x.Over.OrderBy) > 0 {
		sb.WriteString(sep)
		formatOrder(sb, x.Over.OrderBy)
		sep = " "
	}
	if f := x.Over.Frame; f != nil {
		sb.WriteString(sep)
		switch {
		case f.Rows:
			sb.WriteString("ROWS")
		case f.Groups:
			sb.WriteString("GROUPS")
		default:
			sb.WriteString("RANGE")
		}
		sb.WriteString(" BETWEEN ")
		formatBound(sb, f.Start)
		sb.WriteString(" AND ")
		formatBound(sb, f.End)
		if f.Exclude != "" {
			sb.WriteString(" EXCLUDE " + f.Exclude)
		}
	}
	sb.WriteString(")")
}

// ParseExpr parses a single expression.
func ParseExpr(src string) (Expr, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, src: src}
	e, err := p.parseExpr()
	if err == nil {
		err = p.resolveWindows(nil)
	}
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tEOF {
		return nil, p.errf("unexpected trailing input")
	}
	return e, nil
}

func formatBound(sb *fmtBuf, b FrameBound) {
	switch b.Kind {
	case UnboundedPreceding:
		sb.WriteString("UNBOUNDED PRECEDING")
	case UnboundedFollowing:
		sb.WriteString("UNBOUNDED FOLLOWING")
	case CurrentRow:
		sb.WriteString("CURRENT ROW")
	case Preceding:
		formatOperand(sb, b.N)
		sb.WriteString(" PRECEDING")
	default:
		formatOperand(sb, b.N)
		sb.WriteString(" FOLLOWING")
	}
}

// keywords that are quoted when used as identifiers in generated SQL.
var keywords = map[string]bool{
	"ADD": true, "ALL": true, "ALTER": true, "ANALYZE": true, "AUTOINCREMENT": true, "BEGIN": true,
	"CHECK": true, "COLUMN": true, "COMMIT": true, "CONFLICT": true, "CONSTRAINT": true, "CREATE": true,
	"CURRENT": true, "CURRENT_DATE": true, "CURRENT_TIME": true, "CURRENT_TIMESTAMP": true, "DEFAULT": true,
	"DELETE": true, "DO": true, "DROP": true, "EXPLAIN": true, "FALSE": true, "FOLLOWING": true, "FOREIGN": true,
	"FULL": true, "IF": true, "IGNORE": true, "INDEX": true, "INSERT": true, "KEY": true, "NOTHING": true,
	"OVER": true, "PARTITION": true, "PRECEDING": true, "PRIMARY": true, "RANGE": true, "REFERENCES": true,
	"RENAME": true, "REPLACE": true, "RIGHT": true, "ROLLBACK": true, "ROW": true, "ROWS": true, "TABLE": true,
	"TO": true, "TRANSACTION": true, "TRUE": true, "UNBOUNDED": true, "UNIQUE": true, "UPDATE": true,
	"USING": true, "VACUUM": true, "VIEW": true, "WITH": true, "CAST": true, "ESCAPE": true, "GLOB": true,
	"REGEXP": true, "ISNULL": true, "NOTNULL": true, "FILTER": true, "NULLS": true, "WINDOW": true, "FETCH": true,
	"NATURAL": true, "INDEXED": true, "SAVEPOINT": true, "RELEASE": true, "REINDEX": true, "TRIGGER": true,
	"EXCLUDE": true, "GROUPS": true, "GENERATED": true,
}

// QuoteIdent returns name as an SQL identifier, double-quoted when it is
// not a plain identifier or could be read as a keyword.
func QuoteIdent(name string) string {
	plain := name != ""
	for i, r := range name {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9') {
			plain = false
			break
		}
	}
	if plain {
		u := strings.ToUpper(name)
		plain = !reserved[u] && !keywords[u]
	}
	if plain {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
