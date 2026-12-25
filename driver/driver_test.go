package driver_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/knoxxr/bangdb"
	_ "github.com/knoxxr/bangdb/driver"
	"github.com/knoxxr/bangdb/server"
)

func TestDatabaseSQL(t *testing.T) {
	db, err := sql.Open("bangdb", filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE kv (k TEXT PRIMARY KEY, v INTEGER)`); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`INSERT INTO kv VALUES (?, ?), (?, ?)`, "a", 1, "b", 2)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 2 {
		t.Fatalf("rows affected %d", n)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE kv SET v = v * 10`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	stmt, err := db.Prepare(`SELECT v FROM kv WHERE k = ?`)
	if err != nil {
		t.Fatal(err)
	}
	var v int
	if err := stmt.QueryRow("b").Scan(&v); err != nil || v != 2 {
		t.Fatalf("v=%d err=%v", v, err)
	}

	rows, err := db.Query(`SELECT k, v FROM kv ORDER BY k`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var k string
		var v int64
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		got = append(got, k)
	}
	if len(got) != 2 || got[0] != "a" {
		t.Fatalf("got %v", got)
	}
}

func TestMemoryIsSharedAcrossConnections(t *testing.T) {
	db, _ := sql.Open("bangdb", ":memory:")
	defer db.Close()
	db.SetMaxOpenConns(4)
	db.Exec(`CREATE TABLE t (a INT)`)
	db.Exec(`INSERT INTO t VALUES (1)`)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestContextCancellation(t *testing.T) {
	db, _ := sql.Open("bangdb", ":memory:")
	defer db.Close()
	db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`)
	tx, _ := db.Begin()
	for i := 0; i < 3000; i++ {
		tx.Exec(`INSERT INTO t (v) VALUES (?)`, fmt.Sprint(i))
	}
	tx.Commit()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t a JOIN t b ON a.v < b.v`).Scan(&n)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want DeadlineExceeded, got %v", err)
	}
}

func TestReturningThroughDriver(t *testing.T) {
	db, _ := sql.Open("bangdb", ":memory:")
	defer db.Close()
	db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT UNIQUE)`)
	var id int64
	if err := db.QueryRow(`INSERT INTO t (name) VALUES (?) RETURNING id`, "a").Scan(&id); err != nil || id != 1 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	if err := db.QueryRow(`INSERT INTO t (name) VALUES (?) ON CONFLICT (name) DO UPDATE SET name = excluded.name RETURNING id`, "a").Scan(&id); err != nil || id != 1 {
		t.Fatalf("upsert id=%d err=%v", id, err)
	}
}

func TestDriverNamedParamsAndColumnTypes(t *testing.T) {
	db, _ := sql.Open("bangdb", ":memory:")
	defer db.Close()
	db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, name VARCHAR(20), score REAL, data BLOB)`)
	if _, err := db.Exec(`INSERT INTO t (name, score) VALUES (:name, :score)`, sql.Named("name", "kim"), sql.Named("score", 1.5)); err != nil {
		t.Fatal(err)
	}
	stmt, err := db.Prepare(`SELECT id, name, score, data, score * 2 FROM t WHERE name = ?`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stmt.Query(); err == nil {
		t.Fatal("NumInput should make database/sql reject a missing argument")
	}
	rows, err := stmt.Query("kim")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cts, _ := rows.ColumnTypes()
	var got []string
	for _, ct := range cts {
		got = append(got, ct.DatabaseTypeName()+"/"+ct.ScanType().String())
	}
	want := "INTEGER/int64 VARCHAR(20)/string REAL/float64 BLOB/[]uint8 /interface {}"
	if s := fmt.Sprint(strings.Join(got, " ")); s != want {
		t.Fatalf("column types %q, want %q", s, want)
	}
}

func TestDecimalThroughDatabaseSQL(t *testing.T) {
	db, err := sql.Open("bangdb", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`CREATE TABLE m (amount DECIMAL(10,2))`)
	if _, err := db.Exec(`INSERT INTO m VALUES (?), (?)`, "0.10", 0.2); err != nil {
		t.Fatal(err)
	}
	var s string
	var f float64
	if err := db.QueryRow(`SELECT sum(amount), sum(amount) FROM m`).Scan(&s, &f); err != nil {
		t.Fatal(err)
	}
	if s != "0.30" || f != 0.3 {
		t.Fatalf("sum: %q %v", s, f)
	}
}

// A COMMIT that fails because of a deferred foreign key ends the transaction,
// as database/sql expects: the connection goes back to the pool.
func TestFailedCommitRollsBack(t *testing.T) {
	db, err := sql.Open("bangdb", filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE p (id INTEGER PRIMARY KEY);
		CREATE TABLE c (pid INT REFERENCES p DEFERRABLE INITIALLY DEFERRED)`); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []bool{false, true} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO c VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		if parent {
			if _, err := tx.Exec(`INSERT INTO p VALUES (1)`); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); (err == nil) != parent {
			t.Fatalf("commit with parent %v: %v", parent, err)
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM c`).Scan(&n); err != nil || (n == 1) != parent {
			t.Fatalf("%d rows with parent %v (%v)", n, parent, err)
		}
	}
}

func TestOrRollbackThroughDriver(t *testing.T) {
	db, err := sql.Open("bangdb", filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	testOrRollback(t, db)
}

func TestOrRollbackThroughServer(t *testing.T) {
	db, err := bangdb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := server.New(db, server.Options{})
	go s.Serve(ln)
	defer s.Close()
	sdb, err := sql.Open("bangdb", "bangdb://"+ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	testOrRollback(t, sdb)
}

// testOrRollback checks that no statement of a transaction runs on its own
// after INSERT OR ROLLBACK has ended it.
func testOrRollback(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE a (id INTEGER PRIMARY KEY); INSERT INTO a VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	for _, end := range []func(*sql.Tx) error{
		func(tx *sql.Tx) error {
			if err := tx.Commit(); !errors.Is(err, bangdb.ErrTxDone) {
				t.Errorf("Commit: %v", err)
			}
			return nil
		},
		(*sql.Tx).Rollback,
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO a VALUES (2)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT OR ROLLBACK INTO a VALUES (3), (1)`); !errors.Is(err, bangdb.ErrConstraint) {
			t.Fatalf("conflict: %v", err)
		}
		if _, err := tx.Exec(`INSERT INTO a VALUES (4)`); !errors.Is(err, bangdb.ErrTxDone) {
			t.Fatalf("after the rollback: %v", err)
		}
		if err := tx.QueryRow(`SELECT 1`).Scan(new(int)); !errors.Is(err, bangdb.ErrTxDone) {
			t.Fatalf("query after the rollback: %v", err)
		}
		if err := end(tx); err != nil {
			t.Errorf("end: %v", err)
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM a`).Scan(&n); err != nil || n != 1 {
			t.Errorf("%d rows, %v", n, err)
		}
	}
}

func TestTempTables(t *testing.T) {
	db, err := sql.Open("bangdb", filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `CREATE TEMP TABLE t (x INTEGER PRIMARY KEY, y)`); err != nil {
		t.Fatal(err)
	}
	ins, err := c.PrepareContext(ctx, `INSERT INTO t (y) VALUES (?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if res, err := ins.Exec(i * 10); err != nil {
			t.Fatal(err)
		} else if id, _ := res.LastInsertId(); id != int64(i+1) {
			t.Errorf("id %d", id)
		}
	}
	sel, err := c.PrepareContext(ctx, `SELECT sum(y) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	var sum int
	if err := sel.QueryRow().Scan(&sum); err != nil || sum != 30 {
		t.Errorf("sum %d, %v", sum, err)
	}
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&sum); err == nil {
		t.Error("another connection sees the TEMP table")
	}
}
