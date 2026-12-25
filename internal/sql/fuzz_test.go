package sql

import (
	"reflect"
	"strings"
	"testing"
)

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"SELECT a, COUNT(*) FROM t WHERE x IN (1, 2) AND y LIKE 'a%' GROUP BY a HAVING COUNT(*) > 1 ORDER BY 2 DESC LIMIT 3 OFFSET 1",
		"INSERT INTO t (a, b) VALUES (?, 'x''y'), (-9223372036854775808, x'00ff')",
		"CREATE TABLE IF NOT EXISTS t (id INTEGER PRIMARY KEY AUTOINCREMENT, n VARCHAR(10) NOT NULL DEFAULT 'q' UNIQUE)",
		"UPDATE t SET a = CASE WHEN b IS NULL THEN 1 ELSE CAST(b AS INT) END WHERE a BETWEEN 1 AND 2",
		"SELECT * FROM a LEFT JOIN b ON a.id = b.id, c; BEGIN; COMMIT; EXPLAIN DELETE FROM t",
		"SELECT 1 FROM t WHERE (NOT a) IS NULL AND -(-x) < ~b & 0x1F | c << 2 = d IS NOT TRUE OR (a, b) >= (1, 2.5) COLLATE NOCASE",
		"SELECT 1 WHERE a LIKE 'x!%' ESCAPE '!' AND b NOT GLOB 'a*' AND c IS NOT DISTINCT FROM d AND e IN () AND f::DECIMAL(5,2) IN (1)",
		"SELECT 1 WHERE count(DISTINCT x ORDER BY y DESC NULLS FIRST) FILTER (WHERE z) OVER (PARTITION BY a ORDER BY b NULLS LAST GROUPS BETWEEN 1 PRECEDING AND 2 FOLLOWING EXCLUDE TIES) > 0",
		"SELECT sum(x) OVER w, max(y) OVER (w ROWS 1 PRECEDING) FROM a NATURAL FULL JOIN (b JOIN c USING (id)) WINDOW w AS (ORDER BY z)",
		"VALUES (1, 2), (3, 4) UNION SELECT * FROM (VALUES (5, 6)) AS v(a, b) ORDER BY 1 OFFSET 1 ROWS FETCH FIRST ROW ONLY",
		"/* c */ SELECT 1e10, .5, \"q\".x -- end",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		stmts, _, err := Parse(src)
		if err != nil {
			return
		}
		// Formatting any parsed expression must work and re-parse.
		for _, st := range stmts {
			if sel, ok := st.(*Select); ok && sel.Where != nil {
				text := FormatExpr(sel.Where)
				if strings.Contains(text, "SELECT ...") {
					continue // subqueries are abbreviated in FormatExpr
				}
				again, err := ParseExpr(text)
				if err != nil {
					t.Fatalf("FormatExpr output %q does not re-parse: %v", text, err)
				}
				// The text means the same expression (parameters are numbered
				// across the script, so those are not compared).
				if !strings.ContainsAny(text, "?:") && !reflect.DeepEqual(again, sel.Where) {
					t.Fatalf("FormatExpr output %q re-parses as %q", text, FormatExpr(again))
				}
			}
		}
	})
}
