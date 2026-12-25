package bangdb

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/knoxxr/bangdb/internal/engine"
)

// More of TEMP tables is in testdata/sqldiff/temp.txt.

func TestTempBelongsToSession(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE t (x); INSERT INTO t VALUES ('main')`)
	a, b := db.Engine().Conn(), db.Engine().Conn()
	defer a.Close()
	defer b.Close()
	one := func(c interface {
		Exec(string, ...any) (engine.Result, error)
	}, q string) any {
		t.Helper()
		r, err := c.Exec(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if len(r.Rows) == 0 {
			return nil
		}
		return r.Rows[0][0]
	}
	one(a, `CREATE TEMP TABLE t (x); INSERT INTO t VALUES ('a')`)
	one(b, `CREATE TEMP TABLE t (x); INSERT INTO t VALUES ('b')`)
	for _, c := range []struct {
		got  any
		want string
	}{{one(a, `SELECT x FROM t`), "a"}, {one(b, `SELECT x FROM t`), "b"}, {one(db.Engine(), `SELECT x FROM t`), "main"},
		{one(a, `SELECT x FROM main.t`), "main"}} {
		if c.got != c.want {
			t.Errorf("got %v, want %s", c.got, c.want)
		}
	}
	// Streamed rows see them too, and keep what they started with.
	rows, err := a.QueryRows(context.Background(), `SELECT x FROM t UNION ALL SELECT x FROM main.t`)
	if err != nil {
		t.Fatal(err)
	}
	one(a, `DROP TABLE t`)
	n := 0
	for rows.Next() {
		n++
	}
	if rows.Close(); n != 2 || rows.Err() != nil {
		t.Errorf("%d rows, %v", n, rows.Err())
	}
	if got := one(a, `SELECT x FROM t`); got != "main" {
		t.Errorf("after DROP: %v", got)
	}
	b.Close()
	if got := one(b, `SELECT x FROM t`); got != "main" {
		t.Errorf("after Close: %v", got)
	}

	// The statements on the DB itself are a session as well.
	exec(t, db, `CREATE TEMP TABLE only (x); INSERT INTO only VALUES (1)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO only VALUES (2); INSERT INTO t SELECT x FROM only`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := query(t, db, `SELECT count(*), (SELECT count(*) FROM t) FROM only`); got != "1|1" {
		t.Errorf("after Rollback: %v", got)
	}
	if _, err := a.Exec(`SELECT * FROM only`); err == nil {
		t.Error("another session sees the TEMP table of the DB")
	}
}

func TestTempIsNotStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `CREATE TABLE t (id INTEGER PRIMARY KEY, x TEXT) USING btree; INSERT INTO t VALUES (1, 'one')`)
	seq := db.Engine().Seq()
	exec(t, db, `CREATE TEMP TABLE secret (x); INSERT INTO secret VALUES ('hidden'); CREATE TEMP TABLE t (y);
		CREATE TEMP VIEW w AS SELECT * FROM main.t; CREATE TEMP TRIGGER r AFTER INSERT ON main.t BEGIN INSERT INTO secret VALUES (new.x); END`)
	if got := db.Engine().Seq(); got != seq {
		t.Errorf("TEMP objects made %d commits", got-seq)
	}
	var dump bytes.Buffer
	if err := db.Dump(context.Background(), &dump); err != nil {
		t.Fatal(err)
	}
	if s := dump.String(); strings.Contains(s, "secret") || strings.Contains(s, "TEMP") || !strings.Contains(s, "one") {
		t.Errorf("dump:\n%s", s)
	}
	exec(t, db, `VACUUM`)
	if got := query(t, db, `SELECT * FROM secret, w`); got != "hidden|1|one" {
		t.Errorf("after VACUUM: %v", got)
	}
	// An import goes to the database, whatever TEMP objects there are.
	if _, err := db.ImportSQL(context.Background(), strings.NewReader(`CREATE TABLE secret (x) USING btree; INSERT INTO secret VALUES ('import'); INSERT INTO t VALUES (2, 'two');`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ImportCSV(context.Background(), "t", strings.NewReader("id,x\n3,three\n"), nil); err != nil {
		t.Fatal(err)
	}
	if got := query(t, db, `SELECT (SELECT group_concat(x) FROM secret), (SELECT group_concat(x) FROM main.secret), (SELECT count(*) FROM main.t), (SELECT count(*) FROM t)`); got != "hidden|import|3|0" {
		t.Errorf("after import: %v", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := query(t, db, `SELECT (SELECT count(*) FROM t), (SELECT count(*) FROM sqlite_temp_schema), (SELECT x FROM secret)`); got != "3|0|import" {
		t.Errorf("after reopening: %v", got)
	}
}

func TestTempErrors(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE t (id INTEGER PRIMARY KEY, p INT); CREATE TEMP TABLE u (id INTEGER PRIMARY KEY, p INT)`)
	for q, want := range map[string]string{
		`CREATE TEMP INDEX i ON t (p)`:                                     "expected TABLE, VIEW or TRIGGER",
		`CREATE TEMP TABLE main.x (a)`:                                     "cannot be in the schema main",
		`CREATE INDEX main.i ON u (p)`:                                     "no such table: u",
		`CREATE INDEX temp.i ON main.t (p)`:                                "must be in the schema of its table",
		`CREATE CLOSURE c ON u (id, p)`:                                    "TEMP table cannot be the source of a closure",
		`CREATE VIEW v AS SELECT * FROM u`:                                 "no such table: u",
		`CREATE VIEW v AS SELECT * FROM temp.u`:                            "no such table: u",
		`SELECT * FROM main.u`:                                             "no such table: u",
		`SELECT * FROM temp.t`:                                             "no such table: t",
		`SELECT name FROM pragma_table_info('t', 'other')`:                 "unknown database other",
		`CREATE TRIGGER main.r AFTER INSERT ON temp.u BEGIN SELECT 1; END`: "must be in the schema of its table",
		`CREATE TEMP TABLE u (a)`:                                          "already exists",
		`CREATE TEMP TABLE sqlite_x (a)`:                                   "reserved",
		`CREATE TRIGGER r AFTER INSERT ON t BEGIN INSERT INTO u VALUES (1, 1); END; INSERT INTO t VALUES (1, 1)`: "no such table: u",
	} {
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want error containing %q", q, err, want)
		}
	}
	db.Engine().SetReadOnly(true) // a replica
	defer db.Engine().SetReadOnly(false)
	if _, err := db.Exec(`CREATE TEMP TABLE x (a)`); !errors.Is(err, ErrReadOnly) {
		t.Errorf("read-only: %v", err)
	}
}

// Twin names: a rename changes only the views and triggers that mean the
// renamed table.
func TestTempTwinsRename(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE t (a, b); CREATE TEMP TABLE t (a, b); CREATE TABLE log (x);
		CREATE TEMP TRIGGER rm AFTER INSERT ON main.t BEGIN INSERT INTO log VALUES ('main ' || new.a); END;
		CREATE TEMP TRIGGER rt AFTER INSERT ON t BEGIN INSERT INTO log VALUES ('temp ' || new.a); END;
		CREATE TEMP VIEW vm AS SELECT a FROM main.t;
		CREATE TEMP VIEW vt AS SELECT a FROM t`)
	exec(t, db, `ALTER TABLE main.t RENAME COLUMN a TO c; ALTER TABLE t RENAME COLUMN a TO d;
		INSERT INTO main.t VALUES (1, 1); INSERT INTO t VALUES (2, 2)`)
	exec(t, db, `ALTER TABLE t RENAME TO t2; INSERT INTO t VALUES (3, 3); INSERT INTO t2 VALUES (4, 4)`)
	got := query(t, db, `SELECT (SELECT group_concat(x) FROM log), (SELECT group_concat(a) FROM vm), (SELECT group_concat(a) FROM vt)`)
	if got != "main 1,temp 2,main 3,temp 4|1,3|2,4" {
		t.Errorf("got %s", got)
	}
	exec(t, db, `ALTER TABLE t2 RENAME TO t; CREATE TEMP VIEW both AS SELECT x.d, y.c FROM t x, main.t y`)
	if _, err := db.Exec(`ALTER TABLE t RENAME TO z`); err == nil || !strings.Contains(err.Error(), "uses both main.t and temp.t") {
		t.Errorf("got %v", err)
	}
}

// Readers of the session see a transaction in both databases or in neither.
func TestTempCommitIsAtomic(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE m (n INT); INSERT INTO m VALUES (100); CREATE TEMP TABLE s (n INT); INSERT INTO s VALUES (0)`)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				r, err := db.Engine().Query(`SELECT m.n + s.n FROM m, s`)
				if err != nil || len(r.Rows) != 1 || r.Rows[0][0] != int64(100) {
					t.Errorf("sum: %v %v", r.Rows, err)
					return
				}
			}
		}()
	}
	for i := range 200 {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`UPDATE m SET n = n - 1; UPDATE s SET n = n + 1; CREATE TEMP TABLE x (a); DROP TABLE x`); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			err = tx.Rollback()
		} else {
			err = tx.Commit()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if got := query(t, db, `SELECT m.n, s.n FROM m, s`); got != "-60|160" {
		t.Errorf("got %v", got)
	}
	if got := query(t, db, `PRAGMA integrity_check`); got != "ok" {
		t.Errorf("integrity: %v", got)
	}
}
