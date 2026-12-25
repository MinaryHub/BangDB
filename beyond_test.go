package bangdb

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// SQL that SQLite does not have; the results are compared with those of
// statements that mean the same.

func beyondDB(t *testing.T, opts Options) *DB {
	t.Helper()
	db, err := OpenWithOptions(":memory:", &opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec(t, db, `CREATE TABLE s (id INTEGER PRIMARY KEY, r TEXT COLLATE NOCASE, p TEXT, y INT, n INT)`)
	exec(t, db, `CREATE TABLE u (id INTEGER PRIMARY KEY, sid INT, v INT)`)
	exec(t, db, `CREATE INDEX u_sid ON u (sid, v)`)
	exec(t, db, `CREATE INDEX s_y ON s (y)`)
	rnd := rand.New(rand.NewSource(1))
	pick := func(vals ...string) string { return vals[rnd.Intn(len(vals))] }
	for i := 1; i <= 60; i++ {
		exec(t, db, fmt.Sprintf(`INSERT INTO s VALUES (%d, %s, %s, %s, %s)`, i, pick("'e'", "'E'", "'w'", "'n'", "NULL"),
			pick("'a'", "'b'", "NULL"), pick("2020", "2021", "2022", "NULL"), pick("1", "2", "3", "5", "NULL")))
	}
	for i := 1; i <= 100; i++ {
		exec(t, db, fmt.Sprintf(`INSERT INTO u VALUES (%d, %s, %s)`, i, pick("1", "2", "3", "7", "20", "NULL"), pick("1", "2", "3", "4", "NULL")))
	}
	return db
}

func same(t *testing.T, db *DB, a, b string) {
	t.Helper()
	if got, want := query(t, db, a), query(t, db, b); got != want {
		t.Errorf("%s\n got  %s\n want %s\n (%s)", a, got, want, b)
	}
}

func TestQuantifiedComparison(t *testing.T) {
	db := beyondDB(t, Options{})
	for _, op := range []string{"=", "!=", "<>", "<", "<=", ">", ">="} {
		for _, where := range []string{"1", "0", "v IS NOT NULL", "v = 3", "u.sid = s.id", "u.sid = s.id AND v > 1", "v IS NULL"} {
			for _, x := range []string{"n", "n + 1", "'2'", "NULL"} {
				sub := "(SELECT v FROM u WHERE " + where + ")"
				// count() of a comparison leaves out those that are unknown.
				cmp := x + " " + op + " v"
				same(t, db, fmt.Sprintf(`SELECT id, %s %s ANY %s FROM s ORDER BY id`, x, op, sub),
					fmt.Sprintf(`SELECT id, (SELECT CASE WHEN total(%s) > 0 THEN 1 WHEN count(%s) < count(*) THEN NULL ELSE 0 END FROM u WHERE %s) FROM s ORDER BY id`, cmp, cmp, where))
				same(t, db, fmt.Sprintf(`SELECT id, %s %s ALL %s FROM s ORDER BY id`, x, op, sub),
					fmt.Sprintf(`SELECT id, (SELECT CASE WHEN total(NOT %s) > 0 THEN 0 WHEN count(%s) < count(*) THEN NULL ELSE 1 END FROM u WHERE %s) FROM s ORDER BY id`, cmp, cmp, where))
				same(t, db, fmt.Sprintf(`SELECT count(*) FROM s WHERE NOT %s %s SOME %s`, x, op, sub),
					fmt.Sprintf(`SELECT count(*) FROM s WHERE (%s %s ANY %s) = 0`, x, op, sub))
			}
		}
	}
	expect(t, db, `SELECT 'B' > ANY (SELECT 'a' COLLATE NOCASE), (1, 2) = ANY (SELECT 1, 2), (1, 2) <> ALL (VALUES (1, 2), (3, 4)), 2 >= ALL (VALUES (1), (2))`, "1|1|0|1")
	mustFail(t, db, `SELECT (1, 2) < ANY (SELECT 1, 2)`, "row values")
	mustFail(t, db, `SELECT 1 < ALL (SELECT 1, 2)`, "2 columns, expected 1")
	mustFail(t, db, `SELECT 1 < ANY (1, 2)`, "no such function")

	// A NULL is not in an empty list: an index without NULLs cannot help.
	exec(t, db, `CREATE INDEX part ON s (y) WHERE n IS NOT NULL`)
	same(t, db, `SELECT count(*) FROM s WHERE y = 2020 AND n NOT IN ()`, `SELECT count(*) FROM s WHERE y = 2020`)
}

func TestGroupingSets(t *testing.T) {
	for _, opts := range []Options{{}, {SortMemory: 4096}} {
		db := beyondDB(t, opts)
		// Each grouping is like a GROUP BY of its own.
		terms := map[string]string{"r": "r", "p": "p", "y": "y", "h": "coalesce(p, '?') || y"}
		group := func(set string) string {
			var cols, by []string
			for _, k := range []string{"r", "p", "y", "h"} {
				if strings.Contains(set, k) {
					cols, by = append(cols, terms[k]), append(by, terms[k])
				} else {
					cols = append(cols, "NULL")
				}
			}
			q := "SELECT " + strings.Join(cols, ", ") + ", count(*), sum(n), count(DISTINCT id % 7) FROM s"
			if by != nil {
				q += " GROUP BY " + strings.Join(by, ", ")
			}
			return q
		}
		for clause, sets := range map[string][]string{
			"ROLLUP (r, p, y)":                             {"rpy", "rp", "r", ""},
			"r, p WITH ROLLUP":                             {"rp", "r", ""},
			"r, p WITH CUBE":                               {"rp", "r", "p", ""},
			"CUBE (r, p)":                                  {"rp", "r", "p", ""},
			"CUBE (r, (p, y))":                             {"rpy", "r", "py", ""},
			"r, ROLLUP (p, y)":                             {"rpy", "rp", "r"},
			"ROLLUP (r), CUBE (y)":                         {"ry", "r", "y", ""},
			"GROUPING SETS (r, (p, y), ())":                {"r", "py", ""},
			"GROUPING SETS ((r, y), ROLLUP (r), r)":        {"ry", "r", "", "r"},
			"GROUPING SETS (coalesce(p, '?') || y, s.r)":   {"h", "r"},
			"ROLLUP (y, coalesce(s.p, '?') || Y)":          {"yh", "y", ""},
			"GROUPING SETS (GROUPING SETS (y, p), (r, r))": {"y", "p", "r"},
		} {
			var want []string
			for _, set := range sets {
				want = append(want, group(set))
			}
			var cols []string // the others would be of any row of the group
			for _, k := range []string{"r", "p", "y", "h"} {
				if strings.Contains(strings.Join(sets, ""), k) {
					cols = append(cols, terms[k])
				} else {
					cols = append(cols, "NULL")
				}
			}
			order := " ORDER BY 1, 2, 3, 4, 5, 6, 7"
			same(t, db, "SELECT "+strings.Join(cols, ", ")+", count(*), sum(n), count(DISTINCT id % 7) FROM s GROUP BY "+clause+order,
				"SELECT * FROM ("+strings.Join(want, " UNION ALL ")+")"+order)
		}
		same(t, db, `SELECT y, (SELECT count(*) FROM u WHERE u.v = s.y - 2019), GROUPING(y) FROM s GROUP BY ROLLUP (y) ORDER BY 3, 1`,
			`SELECT y, (SELECT count(*) FROM u WHERE u.v = s.y - 2019), 0 FROM s GROUP BY y UNION ALL SELECT NULL, 0, 1 ORDER BY 3, 1`)
	}

	db := open(t)
	exec(t, db, `CREATE TABLE s (r TEXT, p TEXT, n INT); INSERT INTO s VALUES ('e', 'a', 1), ('e', 'b', 2), ('w', 'a', 4), ('w', NULL, 8)`)
	expect(t, db, `SELECT r, p, sum(n), GROUPING(r, p) FROM s GROUP BY ROLLUP (r, p) ORDER BY 4, 1, 2`,
		"e|a|1|0;e|b|2|0;w|NULL|8|0;w|a|4|0;e|NULL|3|1;w|NULL|12|1;NULL|NULL|15|3")
	expect(t, db, `SELECT upper(r) AS x, sum(n) FROM s GROUP BY ROLLUP (x) HAVING sum(n) > 3 ORDER BY sum(n)`, "W|12;NULL|15")
	expect(t, db, `SELECT r, sum(n) FROM s GROUP BY ROLLUP (1)`, "e|3;w|12;NULL|15")
	expect(t, db, `SELECT r, sum(n), rank() OVER (PARTITION BY GROUPING(r) ORDER BY sum(n) DESC) FROM s GROUP BY ROLLUP (r) ORDER BY 2`, "e|3|2;w|12|1;NULL|15|1")
	expect(t, db, `SELECT lower(r), sum(sum(n)) OVER (ORDER BY lower(r)) FROM s GROUP BY ROLLUP (lower(r)) ORDER BY 1`, "NULL|15;e|18;w|30")
	expect(t, db, `SELECT * FROM (SELECT r, sum(n) t FROM s GROUP BY ROLLUP (r)) WHERE r = 'e'`, "e|3")
	expect(t, db, `SELECT r, GROUPING(r) FROM s GROUP BY r`, "e|0;w|0")
	expect(t, db, `SELECT count(*), sum(n) FROM s WHERE 0 GROUP BY ROLLUP (r)`, "0|NULL")
	expect(t, db, `SELECT 1 FROM s WHERE 0 GROUP BY GROUPING SETS ((), (r), ())`, "1;1")
	expect(t, db, `SELECT count(*) FROM s GROUP BY ()`, "4")
	expect(t, db, `SELECT r FROM s WHERE 0 GROUP BY GROUPING SETS (r)`, "")
	mustFail(t, db, `SELECT GROUPING(p) FROM s GROUP BY r`, "not in the GROUP BY")
	mustFail(t, db, `SELECT GROUPING(r) FROM s`, "GROUP BY")
	mustFail(t, db, `SELECT 1 FROM s GROUP BY ROLLUP (sum(n))`, "not allowed in GROUP BY")
	mustFail(t, db, `SELECT 1 FROM s GROUP BY CUBE (1,1,1,1,1,1,1,1,1,1,1,1,1)`, "too many grouping sets")
	mustFail(t, db, `SELECT 1 FROM s GROUP BY ROLLUP (r) WITH ROLLUP`, "WITH ROLLUP")
	// The words are no keywords.
	exec(t, db, `CREATE TABLE w (rollup INT, cube INT, grouping INT); INSERT INTO w VALUES (1, 2, 3)`)
	expect(t, db, `SELECT rollup, cube, grouping FROM w GROUP BY rollup, cube, grouping`, "1|2|3")
}

func TestLateral(t *testing.T) {
	db := beyondDB(t, Options{})
	same(t, db, `SELECT s.id, t.v, t.id FROM s, LATERAL (SELECT * FROM u WHERE u.sid = s.id AND u.v > s.n) t ORDER BY 1, 3`,
		`SELECT s.id, t.v, t.id FROM s, u t WHERE t.sid = s.id AND t.v > s.n ORDER BY 1, 3`)
	same(t, db, `SELECT s.id, t.id FROM s LEFT JOIN LATERAL (SELECT id FROM u WHERE sid = s.id AND v IS NOT NULL ORDER BY v DESC, id LIMIT 2) t ON true ORDER BY 1, 2`,
		`SELECT s.id, t.id FROM s LEFT JOIN (SELECT id, sid, row_number() OVER (PARTITION BY sid ORDER BY v DESC, id) k FROM u WHERE v IS NOT NULL) t ON t.sid = s.id AND k <= 2 ORDER BY 1, 2`)
	same(t, db, `SELECT s.id, c, m FROM s CROSS JOIN LATERAL (SELECT count(*), max(v) FROM u WHERE sid = s.id) AS t(c, m) WHERE c > 0 ORDER BY 1`,
		`SELECT s.id, count(*), max(v) FROM s JOIN u ON sid = s.id GROUP BY s.id ORDER BY 1`)
	same(t, db, `SELECT a.k, b.k FROM s, LATERAL (SELECT s.n * 2 AS k) a, LATERAL (SELECT a.k + 1 AS k UNION ALL SELECT s.id) b ORDER BY s.id, 2`,
		`SELECT n * 2, k FROM (SELECT id, n, n * 2 + 1 AS k FROM s UNION ALL SELECT id, n, id FROM s) ORDER BY id, k`)
	same(t, db, `SELECT id FROM s WHERE EXISTS (SELECT 1 FROM u, LATERAL (SELECT u.v + s.n AS z) q WHERE sid = s.id AND z > 4) ORDER BY 1`,
		`SELECT id FROM s WHERE EXISTS (SELECT 1 FROM u WHERE sid = s.id AND v + s.n > 4) ORDER BY 1`)
	expect(t, db, `SELECT x, j.value FROM (SELECT '[1,2]' AS x) a, LATERAL json_each(a.x) j, LATERAL (SELECT 1) k`, "[1,2]|1;[1,2]|2")
	expect(t, db, `SELECT * FROM LATERAL (SELECT 1 AS one) t`, "1")
	exec(t, db, `CREATE TABLE lateral (a INT); INSERT INTO lateral VALUES (1)`)
	expect(t, db, `SELECT lateral.a, l.a FROM lateral, lateral l`, "1|1")
	explainHas(t, db, `SELECT 1 FROM s, LATERAL (SELECT 1 FROM u WHERE sid = s.id) t`, "SCAN LATERAL SUBQUERY t")
	mustFail(t, db, `SELECT * FROM s, (SELECT s.id) t`, "no such column")
	mustFail(t, db, `SELECT * FROM LATERAL (SELECT u.id) t, u`, "no such column")
	mustFail(t, db, `SELECT * FROM s RIGHT JOIN LATERAL (SELECT s.id AS k) t ON true`, "RIGHT or FULL JOIN")

	// In a view, whose text follows renamed columns.
	exec(t, db, `CREATE VIEW top AS SELECT s.id, t.v FROM s, LATERAL (SELECT max(v) AS v FROM u WHERE u.sid = s.id) t WHERE t.v IS NOT NULL`)
	before := query(t, db, `SELECT * FROM top ORDER BY 1`)
	exec(t, db, `ALTER TABLE u RENAME COLUMN sid TO owner`)
	if after := query(t, db, `SELECT * FROM top ORDER BY 1`); after != before {
		t.Errorf("view after a rename: %s, before: %s", after, before)
	}
	// A subquery as the argument of a table-valued function.
	same(t, db, `SELECT s.id, value FROM s, json_each((SELECT json_group_array(v) FROM u WHERE owner = s.id)) ORDER BY 1, 2`,
		`SELECT owner, v FROM u WHERE owner IN (SELECT id FROM s) ORDER BY 1, 2`)
}

func TestInSubqueryUsesIndex(t *testing.T) {
	db := beyondDB(t, Options{})
	explainHas(t, db, `SELECT * FROM u WHERE id IN (SELECT n FROM s)`, "SEARCH u USING ROWID (rowid IN (SELECT ...))")
	explainHas(t, db, `SELECT * FROM s WHERE y IN (SELECT v + 2018 FROM u)`, "SEARCH s USING INDEX s_y (y IN (SELECT ...))")
	explainHas(t, db, `SELECT * FROM u WHERE sid = 1 AND v IN (SELECT n FROM s)`, "(sid=? AND v IN (SELECT ...))")
	explainHas(t, db, `SELECT * FROM s, u WHERE u.id IN (SELECT q.n FROM s q WHERE q.id = s.id)`, "SEARCH u USING ROWID (rowid IN (SELECT ...))")
	explainHas(t, db, `SELECT * FROM s, u WHERE u.v = s.n AND u.id IN (SELECT n FROM s)`, "SCAN u USING HASH")
	explainHas(t, db, `DELETE FROM u WHERE id IN (SELECT n FROM s)`, "SEARCH u USING ROWID (rowid IN (SELECT ...))")
	explainHas(t, db, `SELECT * FROM u WHERE id IN (SELECT n FROM s) ORDER BY id DESC`, "(ordered by rowid)")
	// Same rows as without the index (+x is no column).
	for _, c := range []struct{ col, sub string }{
		{"id", "SELECT n FROM s"}, {"id", "SELECT n + 0.5 FROM s"}, {"id", "SELECT CAST(n AS TEXT) FROM s"}, {"id", "SELECT id FROM s"},
		{"id", "SELECT n FROM s WHERE 0"}, {"sid", "SELECT id FROM s"}, {"sid", "SELECT NULL"}, {"sid", "SELECT id FROM s WHERE s.id = u.v"},
		{"sid", "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 500) SELECT i FROM c"},
		{"id", "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 500) SELECT i FROM c"},
		{"sid = 7 AND v", "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 500) SELECT i FROM c"},
	} {
		plain := strings.Replace(c.col, "sid = 7 AND v", "+sid = 7 AND +v", 1)
		if plain == c.col {
			plain = "+" + c.col
		}
		for _, order := range []string{"id", "id DESC", "v, id"} {
			same(t, db, fmt.Sprintf(`SELECT * FROM u WHERE %s IN (%s) ORDER BY %s`, c.col, c.sub, order),
				fmt.Sprintf(`SELECT * FROM u WHERE %s IN (%s) ORDER BY %s`, plain, c.sub, order))
		}
	}
	same(t, db, `SELECT s.id, u.id FROM s LEFT JOIN u ON u.sid IN (SELECT q.id FROM s q WHERE q.id = s.id) ORDER BY 1, 2`,
		`SELECT s.id, u.id FROM s LEFT JOIN u ON u.sid = s.id ORDER BY 1, 2`)
	expect(t, db, `SELECT id FROM u WHERE id IN (3, 1, 2, 1, NULL) LIMIT 2`, "1;2")
	mustFail(t, db, `SELECT 1 FROM s JOIN u ON (SELECT c.id) JOIN s c`, "to its right")
}

func TestMutualRecursion(t *testing.T) {
	db := open(t)
	expect(t, db, `WITH RECURSIVE ev(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM od WHERE n < 10), od(n) AS (SELECT n + 1 FROM ev)
		SELECT (SELECT group_concat(n) FROM ev), (SELECT group_concat(n) FROM od)`, "0,2,4,6,8,10|1,3,5,7,9,11")
	// The columns are named by the first SELECT, whichever is computed first.
	expect(t, db, `WITH a AS (SELECT 1 x UNION SELECT x FROM c), c AS (SELECT x + 1 x FROM d WHERE x < 5), d AS (SELECT x FROM a UNION ALL SELECT 100)
		SELECT group_concat(x) FROM (SELECT x FROM a ORDER BY x)`, "1,2,3,4,5")
	expect(t, db, `WITH a AS (SELECT 1 x, 'q' y UNION SELECT * FROM c), c AS (SELECT * FROM a UNION ALL SELECT 7, 'z') SELECT x, y FROM c ORDER BY 1, 2`, "1|q;7|z;7|z")
	expect(t, db, `WITH a(k) AS (SELECT * FROM c), c AS (SELECT 1 z UNION SELECT k + 1 FROM a WHERE k < 4) SELECT * FROM a`, "1;2;3;4")
	expect(t, db, `WITH a AS (SELECT 1 x UNION SELECT x FROM c), c AS (SELECT x + 1 x FROM a WHERE x < 5) SELECT x FROM a WHERE x = 3`, "3")

	// Two-coloured walk through a graph, the same as with one table that
	// has the colour as a column.
	exec(t, db, `CREATE TABLE edge (kind TEXT, a INT, b INT);
		INSERT INTO edge VALUES ('r', 1, 2), ('b', 2, 3), ('r', 3, 4), ('r', 2, 9), ('b', 4, 1), ('b', 4, 5), ('r', 5, 2), ('b', 9, 8)`)
	same(t, db, `WITH red(n) AS (SELECT 1 UNION SELECT b FROM blue JOIN edge ON a = n AND kind = 'b'),
			blue(n) AS (SELECT b FROM edge JOIN red ON a = n WHERE kind = 'r')
		SELECT 'red', n FROM red UNION SELECT 'blue', n FROM blue ORDER BY 1, 2`,
		`WITH walk(colour, n) AS (SELECT 'red', 1 UNION
			SELECT CASE kind WHEN 'r' THEN 'blue' ELSE 'red' END, b FROM walk JOIN edge ON a = n AND kind = CASE colour WHEN 'red' THEN 'r' ELSE 'b' END)
		SELECT * FROM walk ORDER BY 1, 2`)
	// Depending on the row of the enclosing query.
	exec(t, db, `CREATE TABLE s (x INT); INSERT INTO s VALUES (3), (4), (0)`)
	expect(t, db, `SELECT x, (WITH a AS (SELECT s.x AS n UNION ALL SELECT n - 1 FROM c WHERE n > 0), c AS (SELECT n - 1 AS n FROM a) SELECT group_concat(n) FROM a) FROM s`,
		"3|3,1;4|4,2,0;0|0")

	// Names: any CTE of the clause; a table hides the CTE in its own body.
	expect(t, db, `WITH a AS (SELECT * FROM b), b AS (SELECT 1 AS x) SELECT * FROM a`, "1")
	expect(t, db, `WITH s AS (SELECT x FROM s WHERE x > 3) SELECT * FROM s`, "4")
	expect(t, db, `WITH n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3) SELECT * FROM n`, "1;2;3")

	mustFail(t, db, `WITH a AS (SELECT * FROM c), c AS (SELECT * FROM a) SELECT * FROM a`, "circular reference")
	mustFail(t, db, `WITH a AS (SELECT 1 x UNION SELECT x FROM c), c AS (SELECT (SELECT max(x) FROM a) x) SELECT * FROM a`, "not in a subquery")
	mustFail(t, db, `WITH a AS (SELECT 1 x UNION SELECT x FROM c), c AS (SELECT a.x FROM a JOIN c) SELECT * FROM a`, "only name one")
	mustFail(t, db, `WITH a AS (SELECT 1 x UNION SELECT x FROM c), c AS (SELECT p.x FROM a p JOIN a q) SELECT * FROM a`, "exactly once")
	mustFail(t, db, `WITH a AS (SELECT 1 x UNION SELECT x FROM c), c AS (SELECT x FROM a LIMIT 3) SELECT * FROM a`, "LIMIT")
	mustFail(t, db, `WITH a AS (SELECT 1 x EXCEPT SELECT x FROM c), c AS (SELECT x FROM a) SELECT * FROM a`, "not EXCEPT")
	mustFail(t, db, `WITH a AS (SELECT 1 x UNION SELECT * FROM c), c AS (SELECT * FROM a UNION ALL SELECT 7, 'z') SELECT x, y FROM c`, "columns")
}

// TestStringFunctionsBeyondSQLite covers functions that SQLite lacks, so that
// testdata/sqldiff cannot.
func TestStringFunctionsBeyondSQLite(t *testing.T) {
	db := open(t)
	for q, want := range map[string]string{
		`starts_with('hello', 'he'), starts_with('hello', ''), starts_with('hello', 'x'), starts_with(NULL, 'x')`:                      "1|1|0|NULL",
		`split_part('a,b,c', ',', 2), split_part('a,b,c', ',', -1), split_part('a,b,c', ',', 9), split_part('abc', '', 1)`:             "b|c||abc",
		`split_part('a--b', '--', 1), split_part('', ',', 1), split_part(NULL, ',', 1)`:                                                "a||NULL",
		`regexp_replace('a1b22', '[0-9]+', '#'), regexp_replace('john smith', '(\w+) (\w+)', '$2 $1'), regexp_replace(NULL, 'a', 'b')`: "a#b#|smith john|NULL",
		`regexp_substr('tel 010-1234', '[0-9]+-[0-9]+'), regexp_substr('abc', '[0-9]'), regexp_like('abc', 'B')`:                       "010-1234|NULL|0",
		`repeat('ab', 3), repeat('ab', -1), reverse('héllo'), lpad('7', 3, '0'), rpad('ab', 5, 'xy'), lpad('abcdef', 3)`:               "ababab||olléh|007|abxyx|abc",
		`left('hello', 2), right('hello', 2), left('hello', -2), right('hello', -2)`:                                                   "he|lo|hel|llo",
		`md5('abc'), sha1('abc')`: "900150983cd24fb0d6963f7d28e17f72|a9993e364706816aba3e25717850c26c9cd0d89d",
	} {
		expect(t, db, "SELECT "+q, want)
	}
	mustFail(t, db, `SELECT split_part('a,b', ',', 0)`, "split_part")
	mustFail(t, db, `SELECT regexp_replace('abc', '(', 'x')`, "invalid regular expression")
}
