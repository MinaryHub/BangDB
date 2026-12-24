package sql

import (
	"strings"
	"testing"
)

func TestParseValid(t *testing.T) {
	cases := []string{
		"CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY, name VARCHAR(50) NOT NULL, email TEXT UNIQUE, age INT DEFAULT 0)",
		"CREATE TABLE t (a TEXT, b REAL, PRIMARY KEY (a))",
		"CREATE UNIQUE INDEX idx_email ON users (email)",
		"INSERT INTO users (name, age) VALUES ('kim', 30), ('lee', ?)",
		"SELECT u.name, COUNT(*) AS n FROM users u LEFT JOIN orders o ON o.user_id = u.id WHERE u.age BETWEEN 10 AND 20 AND u.name NOT LIKE 'a%' GROUP BY u.name HAVING COUNT(*) > 1 ORDER BY n DESC, 1 LIMIT 10 OFFSET 5",
		"SELECT * FROM a, b WHERE a.id = b.id AND a.x IN (1, 2, 3) AND a.y IS NOT NULL",
		"SELECT CASE WHEN x > 0 THEN 'pos' ELSE 'neg' END, CAST(x AS TEXT), -9223372036854775808 FROM t",
		"UPDATE users SET age = age + 1, name = 'x' WHERE id = ?",
		"DELETE FROM users WHERE id = 1",
		"BEGIN; COMMIT; ROLLBACK",
		"ALTER TABLE users ADD COLUMN created_at TEXT DEFAULT 'now'",
		"EXPLAIN SELECT * FROM t WHERE id = 1",
		"DROP TABLE IF EXISTS users; DROP INDEX idx",
		"SELECT x'00ff', \"weird name\" FROM t -- comment",
		"SELECT * FROM a RIGHT JOIN b ON a.x = b.x FULL OUTER JOIN c USING (x, y) NATURAL LEFT JOIN d",
		"SELECT right.x, full.y FROM t right, u full", // not reserved: aliases
		"SELECT * FROM a LEFT JOIN (b JOIN c ON b.id = c.id) ON a.id = b.id",
		"SELECT * FROM (a CROSS JOIN b), ((SELECT 1) AS x JOIN y ON 1)",
		"SELECT * FROM (SELECT 1), (VALUES (1, 'a')) v(n, s), main.t INDEXED BY ix, u NOT INDEXED",
		"SELECT a glob, b filter FROM t window",
		"SELECT left(s, 2), like('a%', s), 1_000, 0xFF, 1 = NOT 0 FROM main.t WHERE main.t.x NOT NULL",
		"INSERT INTO t AS o DEFAULT VALUES; REPLACE INTO t VALUES (1); INSERT OR ABORT INTO t (a) VALUES (1) RETURNING *",
		"INSERT INTO t VALUES (1) ON CONFLICT (a, lower(b)) WHERE c > 0 DO NOTHING ON CONFLICT DO UPDATE SET (a, b) = (1, 2)",
		"UPDATE OR IGNORE t AS x SET (a, b) = (SELECT 1, 2), c = 3 FROM u JOIN v ON u.id = v.id WHERE x.id = u.id RETURNING a",
		"UPDATE t SET a = 1 ORDER BY b LIMIT 2 OFFSET 1; DELETE FROM t AS x WHERE x.a RETURNING * ORDER BY a LIMIT 1; TRUNCATE TABLE t",
		"SAVEPOINT s; ROLLBACK TO SAVEPOINT s; ROLLBACK TRANSACTION TO s; RELEASE s; BEGIN IMMEDIATE; REINDEX; REINDEX t",
		"CREATE TABLE t AS SELECT 1 AS a; CREATE TABLE u (a INT CONSTRAINT nn NOT NULL ON CONFLICT ABORT, FOREIGN KEY (a) REFERENCES t (a) MATCH FULL ON DELETE SET DEFAULT DEFERRABLE INITIALLY DEFERRED) STRICT, WITHOUT ROWID",
		"CREATE OR REPLACE VIEW v AS SELECT 1; CREATE TRIGGER g INSTEAD OF INSERT ON v BEGIN SELECT 1; END",
		"ALTER TABLE t ALTER COLUMN a SET NOT NULL; ALTER TABLE t ALTER a DROP DEFAULT; ALTER TABLE t ALTER a SET DEFAULT -1",
	}
	for _, c := range cases {
		if _, _, err := Parse(c); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	cases := []string{
		"SELEC 1",
		"SELECT FROM",
		"INSERT INTO t VALUES (1",
		"CREATE TABLE t (a, b",
		"SELECT 'abc",
		"SELECT 9223372036854775808",
		"SELECT ~9223372036854775808",
		"SELECT 1a",
		"SELECT 1__0",
		"SELECT 0x",
		"SELECT 0x10000000000000000",
		"SELECT sum(x) OVER w FROM t",
		"SELECT sum(x) OVER (w PARTITION BY a) FROM t WINDOW w AS (ORDER BY b)",
		"SELECT sum(x) OVER (w ORDER BY a) FROM t WINDOW w AS (ORDER BY b)",
		"VALUES (1, 2), (3)",
		"SELECT a GLOB 'x' ESCAPE 'y'",
		"UPDATE t SET (a, b) = (1, 2, 3)",
		"UPDATE t SET (a, b) = 1",
		"DELETE FROM t ORDER BY a",
		"INSERT INTO t VALUES (1) ON CONFLICT DO NOTHING ON CONFLICT (a) DO NOTHING",
		"SELECT * FROM a NATURAL b",
		"SELECT " + strings.Repeat("(", 100000) + "1" + strings.Repeat(")", 100000),
		"SELECT " + strings.Repeat("- ", 100000) + "1",
		"SELECT " + strings.Repeat("NOT ", 100000) + "1",
		"SELECT * FROM " + strings.Repeat("(", 100000) + "t" + strings.Repeat(")", 100000),
	}
	for _, c := range cases {
		if _, _, err := Parse(c); err == nil {
			t.Errorf("%s: expected error", c)
		}
	}
}

func TestParams(t *testing.T) {
	_, n, err := Parse("INSERT INTO t VALUES (?, ?); SELECT * FROM t WHERE a = ?")
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}
