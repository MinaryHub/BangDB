package bangdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What conflicts do to rows is compared with SQLite in
// testdata/sqldiff/conflict.txt.

func TestOrRollbackEndsTransaction(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, x INT UNIQUE); INSERT INTO a VALUES (1, 1)`)
	err := db.Update(func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO a VALUES (2, 2)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT OR ROLLBACK INTO a VALUES (3, 1)`); !errors.Is(err, ErrConstraint) {
			t.Fatalf("conflict: %v", err)
		}
		if _, err := tx.Exec(`INSERT INTO a VALUES (4, 4)`); !errors.Is(err, ErrTxDone) {
			t.Fatalf("statement after OR ROLLBACK: %v", err)
		}
		return nil
	})
	if !errors.Is(err, ErrTxDone) {
		t.Fatalf("commit after OR ROLLBACK: %v", err)
	}
	expect(t, db, `SELECT id FROM a`, "1")
	exec(t, db, `INSERT INTO a VALUES (5, 5)`) // the write lock is free
	// FAIL keeps the rows before, inside a transaction and without one.
	err = db.Update(func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT OR FAIL INTO a VALUES (6, 6), (7, 1), (8, 8)`); !errors.Is(err, ErrConstraint) {
			t.Fatalf("conflict: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mustFail(t, db, `INSERT OR FAIL INTO a VALUES (9, 9), (10, 1)`, "UNIQUE")
	expect(t, db, `SELECT id FROM a ORDER BY id`, "1;5;6;9")
	exec(t, db, `CREATE TRIGGER g AFTER INSERT ON a BEGIN SELECT RAISE(ROLLBACK, 'no more'); END`)
	if _, err := db.Exec(`INSERT INTO a VALUES (11, 11)`); !errors.Is(err, ErrConstraint) || !strings.Contains(err.Error(), "no more") {
		t.Fatalf("RAISE(ROLLBACK): %v", err)
	}
	checkIntegrity(t, db)
}

func TestConflictClausesStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY ON CONFLICT REPLACE AUTOINCREMENT, x INT UNIQUE ON CONFLICT IGNORE,
			y INT NOT NULL ON CONFLICT FAIL, z INT UNIQUE ON CONFLICT ABORT, UNIQUE (y, x) ON CONFLICT ROLLBACK, UNIQUE (z, y));
		CREATE TABLE b (k TEXT PRIMARY KEY ON CONFLICT REPLACE, v INT);
		CREATE TABLE c (p INT, q INT, r INT, UNIQUE (r) ON CONFLICT FAIL, PRIMARY KEY (p, q) ON CONFLICT IGNORE)`)
	exec(t, db, `ALTER TABLE a ADD COLUMN w INT NOT NULL ON CONFLICT IGNORE DEFAULT 1; ALTER TABLE a ADD COLUMN v INT UNIQUE ON CONFLICT IGNORE`)
	const want = `CREATE TABLE a (
  id INTEGER PRIMARY KEY ON CONFLICT REPLACE AUTOINCREMENT,
  x INT UNIQUE ON CONFLICT IGNORE,
  y INT NOT NULL ON CONFLICT FAIL,
  z INT UNIQUE,
  w INT NOT NULL ON CONFLICT IGNORE DEFAULT 1,
  v INT UNIQUE ON CONFLICT IGNORE,
  UNIQUE (y, x) ON CONFLICT ROLLBACK,
  UNIQUE (z, y)
);
CREATE TABLE b (
  k TEXT PRIMARY KEY ON CONFLICT REPLACE,
  v INT
);
CREATE TABLE c (
  p INT,
  q INT,
  r INT,
  UNIQUE (r) ON CONFLICT FAIL,
  PRIMARY KEY (p, q) ON CONFLICT IGNORE
);`
	schema := func(db *DB) string {
		c := db.e.Catalog()
		text := strings.Join([]string{c.Describe("a"), c.Describe("b"), c.Describe("c")}, "\n")
		return strings.ReplaceAll(text, " USING "+os.Getenv("BANGDB_TEST_STORE"), "")
	}
	check := func(what string, db *DB) {
		t.Helper()
		if got := schema(db); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", what, got, want)
		}
		exec(t, db, `DELETE FROM b; DELETE FROM a; INSERT INTO b VALUES ('k', 1), ('k', 2);
			INSERT INTO a (id, x, y) VALUES (1, 1, 1), (2, 1, 2), (1, 5, 5)`)
		expect(t, db, `SELECT * FROM b`, "k|2")
		expect(t, db, `SELECT id, x FROM a`, "1|5")
	}
	check("new", db)
	exec(t, db, `REINDEX`)
	if err := db.Vacuum(context.Background()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check("reopened", db)
	var dump strings.Builder
	if err := db.Dump(context.Background(), &dump); err != nil {
		t.Fatal(err)
	}
	copied := open(t)
	if _, err := copied.ImportSQL(context.Background(), strings.NewReader(dump.String())); err != nil {
		t.Fatal(err)
	}
	check("imported", copied)
	exec(t, db, `ALTER TABLE a ALTER COLUMN y DROP NOT NULL; ALTER TABLE a ALTER COLUMN y SET NOT NULL`)
	if s := db.e.Catalog().Describe("a"); !strings.Contains(s, "y INT NOT NULL,") {
		t.Errorf("after SET NOT NULL: %s", s)
	}
}
