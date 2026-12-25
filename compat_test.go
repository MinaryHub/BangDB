package bangdb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// File format compatibility: testdata/compat holds databases written by
// earlier releases (format 3, and format 4 = encrypted). Every later build
// must open them, read the same data, pass the integrity check and accept
// writes. Never regenerate an existing fixture: add a new one when the
// format changes (BANGDB_WRITE_FIXTURES=1 writes missing ones).
var compatKey = bytes.Repeat([]byte{0x42}, 32)

const compatSchema = `
PRAGMA user_version = 3;
CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL COLLATE NOCASE UNIQUE, age INT CHECK (age >= 0), data BLOB);
CREATE TABLE orders (id INTEGER PRIMARY KEY, user_id INT NOT NULL REFERENCES users ON DELETE CASCADE, amount REAL, note TEXT DEFAULT 'none');
CREATE INDEX orders_user ON orders (user_id, amount);
CREATE TABLE metrics (ts INTEGER NOT NULL, host TEXT, v REAL) USING timeseries WITH (time_column = ts, block_rows = 16);
CREATE VIEW totals AS SELECT user_id, sum(amount) AS total FROM orders GROUP BY user_id;
INSERT INTO users (name, age, data) VALUES ('kim', 31, x'00ff'), ('Lee', 25, NULL), ('park', NULL, x'');
DELETE FROM users WHERE name = 'park';
INSERT INTO orders (user_id, amount) VALUES (1, 12.5), (1, 2.25), (2, 1200);
`

// compatQueries and their results as of the fixture's release.
var compatQueries = [][2]string{
	{"SELECT id, name, age, hex(data) FROM users ORDER BY id", "1|kim|31|00FF;2|Lee|25|"},
	{"SELECT * FROM orders ORDER BY id", "1|1|12.5|none;2|1|2.25|none;3|2|1200|none"},
	{"SELECT * FROM totals ORDER BY user_id", "1|14.75;2|1200"},
	{"SELECT count(*), min(ts), max(ts), round(sum(v), 2) FROM metrics", "40|1000|1039|780"},
	{"SELECT name FROM users WHERE name = 'LEE'", "Lee"},
	{"PRAGMA user_version", "3"},
}

func writeCompatFixture(t *testing.T, path string, key []byte) {
	db, err := OpenWithOptions(path, &Options{EncryptionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, compatSchema)
	for i := 0; i < 40; i++ {
		exec(t, db, "INSERT INTO metrics VALUES (?, ?, ?)", 1000+i, "h", float64(i))
	}
	if err := db.Engine().Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	os.Remove(path + "-wal")
}

func TestFormatCompatibility(t *testing.T) {
	durableOnly(t)
	for _, f := range []struct {
		name string
		key  []byte
	}{{"format3.db", nil}, {"format4-encrypted.db", compatKey}} {
		t.Run(f.name, func(t *testing.T) {
			src := filepath.Join("testdata", "compat", f.name)
			if _, err := os.Stat(src); os.IsNotExist(err) {
				if os.Getenv("BANGDB_WRITE_FIXTURES") == "" {
					t.Fatalf("missing fixture %s (run with BANGDB_WRITE_FIXTURES=1 once)", src)
				}
				writeCompatFixture(t, src, f.key)
			}
			path := copyFixture(t, src)
			db, err := OpenWithOptions(path, &Options{EncryptionKey: f.key})
			if err != nil {
				t.Fatalf("cannot open a file of an earlier release: %v", err)
			}
			defer db.Close()
			for _, q := range compatQueries {
				expect(t, db, q[0], q[1])
			}
			checkIntegrity(t, db)
			exec(t, db, "INSERT INTO users (name) VALUES ('new')")
			expect(t, db, "SELECT id FROM users WHERE name = 'new'", "4") // AUTOINCREMENT state kept
			exec(t, db, "DELETE FROM users WHERE id = 1")
			expect(t, db, "SELECT count(*) FROM orders", "1") // FK action kept
			var buf bytes.Buffer
			if err := db.Dump(context.Background(), &buf); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// copyFixture returns a copy of a fixture: opening may recover or write.
func copyFixture(t *testing.T, src string) string {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), filepath.Base(src))
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// expression-indexes.db was written by 0.7 before expressions followed
// SQLite's rules: the text of a REAL 1.0 was '1'. Its indexes hold entries
// that queries would no longer find, so they are not used until the first
// write has rebuilt them.
func TestIndexesWithOlderRules(t *testing.T) {
	durableOnly(t)
	db, err := Open(copyFixture(t, filepath.Join("testdata", "compat", "expression-indexes.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const byText, bySub = `SELECT id FROM t WHERE r || '' = '1.0'`, `SELECT id FROM t WHERE substr(s, 0, 3) = 'Ab' AND i = 1`
	results := func(plan1, plan2 string) {
		t.Helper()
		expect(t, db, "EXPLAIN "+byText, plan1)
		expect(t, db, byText, "1")
		expect(t, db, "EXPLAIN "+bySub, plan2)
		expect(t, db, bySub, "1")
		// The rules for lower(text) are the same as before.
		expect(t, db, `EXPLAIN SELECT id FROM t WHERE lower(s) = 'abc'`, "SEARCH t USING INDEX t_lower (LOWER(s)=?)")
		expect(t, db, `SELECT id FROM t WHERE lower(s) = 'abc'`, "1;4")
		checkIntegrity(t, db)
	}
	results("SCAN t", "SCAN t")
	expect(t, db, `SELECT * FROM v`, "1|1.0;2|2.5;4|40.0")
	expect(t, db, `SELECT id, g FROM t`, "1|1!;2|2.5!;3|NULL;4|40!") // stored values stay
	exec(t, db, `CREATE TABLE other (x)`)                            // the first write
	results("SEARCH t USING INDEX t_text ((r || '')=?)", "SEARCH t USING INDEX t_sub (SUBSTR(s, 0, 3)=? AND i=?)")
	exec(t, db, `UPDATE t SET s = 'q' WHERE id = 2; UPDATE t SET i = 101 WHERE id = 4`)
	expect(t, db, `SELECT * FROM lg`, "4>101")
	expect(t, db, `SELECT id, g FROM t WHERE id IN (2, 4)`, "2|2.5!;4|40.0!")
}

// lost-unique.db was written by 0.7, which left out the index of UNIQUE on a
// column that is also the first one of a composite primary key: the table
// has duplicates. integrity_check finds that, and REINDEX adds the index.
func TestUniqueLostByOlderVersion(t *testing.T) {
	durableOnly(t)
	db, err := Open(copyFixture(t, filepath.Join("testdata", "compat", "lost-unique.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expect(t, db, "SELECT * FROM t ORDER BY a, b", "1|1;1|2;2|1")
	expect(t, db, "SELECT count(*), min(integrity_check LIKE '%UNIQUE%(a)%REINDEX t%') FROM pragma_integrity_check", "1|1")
	exec(t, db, "INSERT INTO t VALUES (2, 2)") // as before
	if _, err := db.Exec("REINDEX t"); err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: t.a") {
		t.Fatalf("REINDEX with duplicates: %v", err)
	}
	exec(t, db, "DELETE FROM t WHERE b = 2; REINDEX t")
	checkIntegrity(t, db)
	if _, err := db.Exec("INSERT INTO t VALUES (2, 2)"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("duplicate after REINDEX: %v", err)
	}
	expect(t, db, "SELECT name FROM pragma_index_list('t') ORDER BY 1", "bangdb_autoindex_t_a;bangdb_autoindex_t_pk")
	if _, err := db.Exec("INSERT INTO ok VALUES (1, 2, 2)"); err == nil {
		t.Fatal("UNIQUE (pk) is not enforced")
	}
}
