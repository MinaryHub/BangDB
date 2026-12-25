package bangdb

import (
	"strings"
	"testing"
)

func TestCoveringIndex(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE t (id INTEGER PRIMARY KEY, k TEXT, n INT, f REAL, b BLOB, ci TEXT COLLATE NOCASE, pad TEXT);
		CREATE INDEX t_k ON t (k, n);
		CREATE INDEX t_f ON t (f, b);
		CREATE INDEX t_ci ON t (ci)`)
	long := strings.Repeat("z", 3000)
	exec(t, db, `INSERT INTO t (k, n, f, b, ci, pad) VALUES
		('a', 1, 1.5, x'00ff', 'Abc', 'p1'), ('a', 2, -0.25, x'', 'abd', 'p2'),
		('b', NULL, NULL, NULL, 'X', 'p3'), ('a'||char(0)||'z', 3, 1e300, x'0001', 'y', 'p4'), (?, 4, 2.0, NULL, NULL, 'p5')`, long+"1")
	exec(t, db, "INSERT INTO t (k, n, pad) VALUES (?, 5, 'p6')", long+"2")

	for _, c := range []struct{ q, plan, want string }{
		{"SELECT id, k, n FROM t WHERE k = 'a' ORDER BY n", "COVERING INDEX t_k", "1|a|1;2|a|2"},
		{"SELECT count(*) FROM t WHERE k >= 'a'", "COVERING INDEX t_k", "6"},
		{"SELECT length(k), n FROM t WHERE k > 'b' ORDER BY n", "COVERING INDEX t_k", "3001|4;3001|5"}, // cut long keys: rows are read
		{"SELECT hex(k), n FROM t WHERE k > 'a' AND k < 'b'", "COVERING INDEX t_k", "61007A|3"},
		{"SELECT f, hex(b) FROM t WHERE f > 0 ORDER BY f", "COVERING INDEX t_f", "1.5|00FF;2|;1e+300|0001"},
		{"SELECT f, typeof(b) FROM t WHERE f < 0", "COVERING INDEX t_f", "-0.25|blob"},
		{"SELECT k, pad FROM t WHERE k = 'a' ORDER BY pad", "USING INDEX t_k", "a|p1;a|p2"},
		{"SELECT ci FROM t WHERE ci = 'ABC'", "USING INDEX t_ci", "Abc"}, // folded key: not covering
		{"SELECT id FROM t WHERE ci = 'ABC'", "USING INDEX t_ci", "1"},   // the filter rechecks ci
		{"SELECT k, (SELECT pad FROM t t2 WHERE t2.id = t.id) FROM t WHERE k = 'b'", "COVERING INDEX t_k", "b|p3"},
		{"SELECT k FROM t WHERE k = 'b' AND EXISTS (SELECT 1 WHERE t.pad = 'p3')", "USING INDEX t_k", "b"},
	} {
		plan := query(t, db, "EXPLAIN "+c.q)
		if !strings.Contains(plan, c.plan) {
			t.Errorf("%s: plan %s, want %s", c.q, plan, c.plan)
		}
		expect(t, db, c.q, c.want)
	}
	// Joins: the inner level can be covered too.
	exec(t, db, "CREATE TABLE u (id INTEGER PRIMARY KEY, tk TEXT, w INT); CREATE INDEX u_tk ON u (tk, w); INSERT INTO u (tk, w) VALUES ('a', 10), ('a', 20), ('b', 30)")
	expect(t, db, "SELECT t.id, u.w FROM t JOIN u ON u.tk = t.k WHERE t.n < 3 ORDER BY 1, 2", "1|10;1|20;2|10;2|20")
}

// Queries read only the columns they use. Rows from before ADD COLUMN lack
// some, and every way to find rows must give the same.
func TestUsedColumns(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, x INT, y TEXT, z REAL);
		INSERT INTO a VALUES (1, 10, 'one', 1.5), (2, 20, 'two', NULL), (3, 30, 'three', 3.5);
		ALTER TABLE a ADD COLUMN n INT DEFAULT 7;
		ALTER TABLE a ADD COLUMN m TEXT DEFAULT 'new';
		INSERT INTO a VALUES (4, 10, 'four', 4.5, 8, NULL);
		CREATE TABLE b (k INT, x INT, t TEXT);
		INSERT INTO b VALUES (1, 30, 'b1'), (2, 10, 'b2'), (3, 99, 'b3')`)
	queries := [][2]string{
		{"SELECT count(*) FROM a", "4"},
		{"SELECT m FROM a", "new;new;new;NULL"},
		{"SELECT n, y FROM a WHERE z > 1", "7|one;7|three;8|four"},
		{"SELECT sum(n) FROM a WHERE m = 'new'", "21"},
		{"SELECT y, m FROM a WHERE id = 3", "three|new"},
		{"SELECT y FROM a WHERE id = 1 OR x = 10", "one;four"},
		{"SELECT a.id, b.t, a.m FROM b JOIN a ON a.x = b.x ORDER BY 1", "1|b2|new;3|b1|new;4|b2|NULL"},
		{"SELECT b.k, a.y FROM b LEFT JOIN a ON a.x = b.x ORDER BY 1, 2", "1|three;2|four;2|one;3|NULL"},
		{"SELECT b.k, a.y FROM a RIGHT JOIN b ON a.x = b.x AND a.n = 7 ORDER BY 1, 2", "1|three;2|one;3|NULL"},
		{"SELECT b.k, a.n FROM b FULL JOIN a ON a.x = b.x ORDER BY 1, 2", "NULL|7;1|7;2|7;2|8;3|NULL"},
		{"SELECT y, (SELECT t FROM b WHERE b.x = a.x) FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.x = a.x)", "one|b2;three|b1;four|b2"},
		{"SELECT x, max(z), y FROM a GROUP BY x ORDER BY x", "10|4.5|four;20|NULL|two;30|3.5|three"},
		{"SELECT id, sum(n) OVER (PARTITION BY x ORDER BY id) FROM a ORDER BY id", "1|7;2|7;3|7;4|15"},
	}
	for _, index := range []string{"", "CREATE INDEX a_x ON a (x)", "CREATE INDEX a_xy ON a (x, y); CREATE INDEX b_x ON b (x)"} {
		exec(t, db, index)
		for _, q := range queries {
			expect(t, db, q[0], q[1])
		}
	}
	exec(t, db, "UPDATE a SET z = z + 1 WHERE n = 7; DELETE FROM a WHERE m IS NULL")
	expect(t, db, "SELECT * FROM a", "1|10|one|2.5|7|new;2|20|two|NULL|7|new;3|30|three|4.5|7|new")
	checkIntegrity(t, db)
}
