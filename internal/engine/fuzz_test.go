package engine

import (
	"context"
	"strings"
	"testing"
	"time"
)

// FuzzExec runs arbitrary SQL against a small database: statements may fail,
// but must not panic, and the database must stay structurally sound.
func FuzzExec(f *testing.F) {
	for _, s := range []string{
		"INSERT INTO t (name, n) VALUES ('x', 1)",
		"SELECT name, SUM(n) FROM t GROUP BY name HAVING SUM(n) > 1 ORDER BY 2",
		"UPDATE t SET n = n * 2, name = UPPER(name) WHERE id IN (1, 2)",
		"DELETE FROM t WHERE n BETWEEN 1 AND 3",
		"SELECT * FROM t a LEFT JOIN u b ON b.tid = a.id WHERE b.v IS NULL",
		"CREATE INDEX i ON t (n); SELECT * FROM t WHERE n > 1.5",
		"ALTER TABLE t ADD COLUMN z REAL DEFAULT 1.5; SELECT z FROM t",
		"INSERT INTO u (tid, v) VALUES (1, x'00'), (2, NULL); SELECT LENGTH(v), TYPEOF(v) FROM u",
		"SELECT SUBSTR(name, -1, 2), ROUND(n / 3.0, 1), COALESCE(NULL, n), CAST(name AS INTEGER) FROM t",
		"DROP TABLE u; CREATE TABLE u (k TEXT PRIMARY KEY)",
		"INSERT INTO t (name, n) VALUES ('a', 5) ON CONFLICT (name) DO UPDATE SET n = excluded.n + t.n WHERE excluded.n > 0 RETURNING *",
		"INSERT OR REPLACE INTO t (id, name) SELECT id + 1, name || 'x' FROM t RETURNING id",
		"CREATE TABLE p (a INT, b TEXT, c REAL, PRIMARY KEY (a, b), UNIQUE (b, c)); INSERT INTO p VALUES (1, 'x', 1.5) ON CONFLICT DO NOTHING",
		"UPDATE u SET tid = tid + 1 WHERE tid IN (1, 3) RETURNING rowid, tid; DELETE FROM u RETURNING v",
		"SELECT name, (SELECT COUNT(*) FROM u WHERE u.tid = t.id) FROM t WHERE EXISTS (SELECT 1 FROM u WHERE tid = t.id)",
		"SELECT * FROM (SELECT n, COUNT(*) c FROM t GROUP BY n) x JOIN t ON t.n = x.n WHERE t.id NOT IN (SELECT tid FROM u)",
		"SELECT n FROM t UNION SELECT tid FROM u INTERSECT SELECT 1 EXCEPT SELECT NULL ORDER BY 1 DESC LIMIT 2",
		"UPDATE t SET n = (SELECT MAX(tid) FROM u WHERE tid < t.id) WHERE id IN (SELECT tid FROM u UNION ALL SELECT 2)",
		"SELECT * FROM t WHERE n = 1 OR name = 'b' OR id IN (2, 3) ORDER BY id DESC LIMIT 2",
		"SELECT t.id, u.v FROM t JOIN u ON u.v = t.name LEFT JOIN t t2 ON t2.n = u.tid ORDER BY t.id",
		"SELECT * FROM t WHERE name > 'a' ORDER BY name DESC, id DESC LIMIT 1 OFFSET 1",
		"CREATE TABLE c (k TEXT UNIQUE COLLATE NOCASE, r TEXT COLLATE RTRIM); INSERT INTO c VALUES ('A', 'x '), ('b', 'y') ON CONFLICT DO NOTHING; SELECT * FROM c WHERE k = 'a' OR r = 'x' ORDER BY k COLLATE BINARY DESC",
		"SELECT date('2026-01-31', '+1 month', 'start of day'), strftime('%Y %j %W %s %f', 'now'), julianday(2451545.5), datetime(0, 'unixepoch', 'localtime')",
		"ALTER TABLE t RENAME COLUMN n TO m; ALTER TABLE t DROP COLUMN m; ALTER TABLE t RENAME TO t2; SELECT * FROM t2",
		"CREATE TABLE f (id INTEGER PRIMARY KEY, tid INT REFERENCES t ON DELETE CASCADE ON UPDATE SET NULL, up INT REFERENCES f ON DELETE SET NULL, CHECK (id > 0)); INSERT INTO f VALUES (1, 1, NULL), (2, 2, 1); DELETE FROM t WHERE id = 1; UPDATE t SET id = 9",
		"DELETE FROM t WHERE id > 1; VACUUM; SELECT * FROM t",
		"CREATE TABLE s (ts INTEGER NOT NULL, v REAL, tag TEXT) USING timeseries WITH (time_column = ts, block_rows = 16, retention = 50); INSERT INTO s SELECT id * 7, n, name FROM t; UPDATE s SET ts = ts + 3 WHERE v > 1; DELETE FROM s WHERE ts BETWEEN 5 AND 20; SELECT time_bucket(10, ts) b, count(*), avg(v) FROM s WHERE ts >= 0 GROUP BY b ORDER BY b DESC",
		"CREATE TABLE m (id INTEGER PRIMARY KEY, k TEXT UNIQUE, v REAL) USING memory; CREATE INDEX m_v ON m (v); INSERT INTO m (k, v) SELECT name, n FROM t; UPDATE m SET v = v * 2 WHERE k > 'a'; DELETE FROM m WHERE id % 2 = 0; SELECT * FROM m ORDER BY v DESC LIMIT 3",
		"CREATE VIEW v (a, b) AS SELECT name, COUNT(*) FROM t GROUP BY name; SELECT * FROM v JOIN t ON t.name = v.a WHERE b > 0; DROP VIEW v",
		"SELECT name, n, rank() OVER (PARTITION BY n % 2 ORDER BY name DESC), sum(n) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 2 FOLLOWING), lag(name, 2, 'z') OVER (ORDER BY n), ntile(2) OVER () FROM t ORDER BY 3",
		"SELECT json_set(json_object('a', name, 'n', json_array(n, id)), '$.n[#]', 1, '$.x.y', 2) -> 'n' ->> 1, json_group_array(json_extract('{\"k\":[1,2]}', '$.k[#-1]')) FROM t GROUP BY n",
		"WITH RECURSIVE c(n, p) AS (SELECT 1, 'a' UNION SELECT n + 1, p || name FROM c JOIN t ON t.id = c.n WHERE n < 5 ORDER BY 2 DESC LIMIT 9 OFFSET 1), d AS (SELECT MAX(n) m FROM c) SELECT * FROM c, d WHERE n IN (SELECT tid FROM u) UNION ALL SELECT n, NULL, 0 FROM c",
		"WITH x AS (SELECT id FROM t WHERE n > 0) UPDATE u SET tid = (SELECT MAX(id) FROM x) WHERE tid IN (SELECT id FROM x); WITH x AS (SELECT 1 AS a) INSERT INTO u (tid) SELECT a FROM x; WITH t AS (SELECT 2 AS id) DELETE FROM t WHERE id IN (SELECT id FROM t)",
		"CREATE UNIQUE INDEX e1 ON t (lower(name), n + 1); CREATE INDEX e2 ON t (name || n) WHERE n > 0; CREATE INDEX e3 ON u (length(v), tid); UPDATE t SET name = upper(name), n = n + 1; SELECT * FROM t WHERE lower(name) = 'a' AND n + 1 IN (2, 3.0) ORDER BY lower(name) DESC; DELETE FROM t WHERE name || n > 'a'; ALTER TABLE t RENAME COLUMN n TO m",
		"CREATE TABLE g (id INTEGER PRIMARY KEY, a INT, b TEXT, s INT AS (a * 2 + id) STORED, k TEXT GENERATED ALWAYS AS (lower(b) || a) UNIQUE, CHECK (s <> 13)); INSERT INTO g (a, b) SELECT n, name FROM t; INSERT INTO g VALUES (9, 1, 'A') ON CONFLICT DO NOTHING; UPDATE g SET a = a + 1 RETURNING s, k; ALTER TABLE g DROP COLUMN s; SELECT * FROM g",
		"SELECT t.id, j.key, j.value, j.fullkey FROM t, json_each(json_array(t.n, t.name, json_object('k', t.id))) j WHERE j.type <> 'null'; SELECT fullkey, atom FROM json_tree('{\"a\":[1,{\"b\":null}]}', '$.a') ORDER BY id DESC; SELECT g.value, t.name FROM generate_series(3, 0, -1) g LEFT JOIN t ON t.id = g.value",
		"SELECT * FROM t a FULL JOIN u b ON b.tid = a.id RIGHT JOIN (t c JOIN u d ON d.tid = c.id) ON c.id = a.id; SELECT * FROM t NATURAL LEFT JOIN u; SELECT id, * FROM t FULL JOIN u USING (id) FULL JOIN (VALUES (1), (9)) x (id) USING (id) WHERE id > 0",
		"SELECT count(*) FILTER (WHERE n > 1), group_concat(DISTINCT name ORDER BY name DESC), total(n) FROM t; SELECT sum(n) OVER w, avg(n) OVER (w RANGE BETWEEN 1 PRECEDING AND 0.5 FOLLOWING EXCLUDE TIES), count(*) OVER (ORDER BY n GROUPS BETWEEN CURRENT ROW AND 1 FOLLOWING EXCLUDE GROUP) FROM t WINDOW w AS (ORDER BY n)",
		"SELECT (id, n) IN (SELECT tid, 1 FROM u), (1, name) < (id, 'b'), n IS DISTINCT FROM id, n & 3 | ~id << 2, name GLOB '[a-b]*', name REGEXP '^a', CASE WHEN n THEN 1 END, x'41' || name, CAST(n AS NUMERIC), 9223372036854775807 + n, n COLLATE NOCASE FROM t",
		"SAVEPOINT a; INSERT INTO t (name) VALUES ('s'); SAVEPOINT b; DELETE FROM t; CREATE TABLE z (a); ROLLBACK TO b; RELEASE a; BEGIN; UPDATE t SET n = 0; SAVEPOINT a; DROP TABLE u; ROLLBACK TO a; COMMIT",
		"CREATE TABLE z AS SELECT id, name, n * 1.5 AS x FROM t; UPDATE t SET (n, name) = (z.x, z.name || 'z') FROM z JOIN u ON u.tid = z.id WHERE z.id = t.id; UPDATE OR IGNORE t SET id = 1; UPDATE t SET n = 5 ORDER BY id DESC LIMIT 1; DELETE FROM t ORDER BY n LIMIT 1 OFFSET 1; INSERT INTO t DEFAULT VALUES",
		"INSERT INTO t (id, name) VALUES (1, 'b') ON CONFLICT (name) DO UPDATE SET n = 1 ON CONFLICT (id) DO UPDATE SET name = excluded.name || 'q' ON CONFLICT DO NOTHING; REPLACE INTO t VALUES (1, 'c', 2); TRUNCATE TABLE u; REINDEX; REINDEX t",
		"ALTER TABLE t ADD COLUMN r INT REFERENCES t; ALTER TABLE t ADD COLUMN g INT AS (n + id) CHECK (g <> 7); ALTER TABLE t ALTER COLUMN n SET DEFAULT 4; ALTER TABLE t ALTER COLUMN name SET NOT NULL; ALTER TABLE t ALTER COLUMN n DROP DEFAULT; INSERT INTO t (name) VALUES ('d'); SELECT * FROM t",
		"CREATE VIEW v AS SELECT id, name FROM t; CREATE TRIGGER vi INSTEAD OF UPDATE ON v BEGIN UPDATE t SET name = NEW.name || OLD.id WHERE id = OLD.id; INSERT INTO u (tid) VALUES (NEW.id); END; CREATE TRIGGER ta AFTER UPDATE OF name ON t WHEN NEW.n > 0 BEGIN DELETE FROM u WHERE tid = OLD.id; END; UPDATE v SET name = 'k'; ALTER TABLE t RENAME TO t9; ALTER TABLE t9 RENAME COLUMN name TO label; SELECT * FROM v; CREATE OR REPLACE VIEW v AS SELECT 1",
		"CREATE TABLE p (id INTEGER PRIMARY KEY); CREATE TABLE d (id INT DEFAULT 0 REFERENCES p ON DELETE SET DEFAULT DEFERRABLE INITIALLY DEFERRED); BEGIN; INSERT INTO d VALUES (5); INSERT INTO p VALUES (5), (0); COMMIT; DELETE FROM p WHERE id = 5; PRAGMA foreign_key_check; SELECT * FROM sqlite_schema s, pragma_table_info(s.name) c WHERE c.pk; SELECT * FROM sqlite_sequence",
		"CREATE INDEX nc ON t (name COLLATE NOCASE DESC, n); SELECT * FROM t WHERE name = 'A' COLLATE NOCASE AND n > 0 ORDER BY name COLLATE NOCASE DESC, n; SELECT date('now', 'weekday 2', '-1 month', 'ceiling'), timediff('2024-01-01', '2023-05-06 07:08'), printf('%+08.3f|%-5s|%,d|%Q', n, name, id * 100000, name), json_pretty(json_group_object(id, name)) FROM t",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		db, err := Open(":memory:", &Options{QueryTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT UNIQUE, n INT);
			CREATE TABLE u (id INTEGER PRIMARY KEY AUTOINCREMENT, tid INT, v BLOB);
			CREATE INDEX u_tid ON u (tid);
			INSERT INTO t (name, n) VALUES ('a', 1), ('b', 2), ('c', NULL);
			INSERT INTO u (tid, v) VALUES (1, x'01'), (3, NULL)`); err != nil {
			t.Fatal(err)
		}
		if need, err := db.SQLAccess(src); err != nil || need == AccessLocal {
			return // VACUUM INTO would write files
		}
		db.Exec(src)
		if rows, err := db.QueryRows(context.Background(), src); err == nil {
			for rows.Next() {
			}
			rows.Close()
		}
		problems, err := db.IntegrityCheck(context.Background())
		if err != nil || len(problems) > 0 {
			t.Fatalf("after %q: %v\n%s", src, err, strings.Join(problems, "\n"))
		}
	})
}

// FuzzJSONB decodes arbitrary bytes as JSONB: they are refused, or give a
// value that has the same meaning when it is encoded again.
func FuzzJSONB(f *testing.F) {
	for _, s := range []string{`null`, `[1,2.5,"a\"b",{"k":[true,false]}]`, `{"long":"0123456789012345678901234567890"}`, `-0.5e10`} {
		doc, err := parseJSON(s)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(encodeJSONB(nil, doc))
	}
	f.Add([]byte("\x44\x30x1F"))
	f.Add([]byte("\x36-.5"))
	f.Add([]byte("\x59\\x41\\'"))
	f.Fuzz(func(t *testing.T, b []byte) {
		doc, ok := decodeJSONB(b)
		if !ok {
			return
		}
		text := jsonString(doc)
		if again, ok := decodeJSONB(encodeJSONB(nil, doc)); !ok || jsonString(again) != text {
			t.Fatalf("%x: %s became %s", b, text, jsonString(again))
		}
		if parsed, err := parseJSON(text); err != nil || jsonString(parsed) != text {
			t.Fatalf("%x: %s is not JSON: %v", b, text, err)
		}
	})
}
