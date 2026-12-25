package bangdb

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// The parts of SQL that SQLite lacks or treats differently; the rest is
// covered by TestSQLDiff.

func TestExtraFunctions(t *testing.T) {
	db := open(t)
	expect(t, db, `SELECT left('hello', 2), right('hello', 2), lpad('5', 3, '0'), rpad('5', 3, '0'), reverse('abc'), repeat('ab', 3)`,
		"he|lo|005|500|cba|ababab")
	expect(t, db, `SELECT greatest(1, NULL, 3), least(1, 2, NULL), max(1, NULL, 3)`, "3|1|NULL")
	expect(t, db, `SELECT md5('a'), sha256('a')`,
		"0cc175b9c0f1b6a831c399e269772661|ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb")
	expect(t, db, `SELECT length(gen_random_uuid()), gen_random_uuid() = gen_random_uuid()`, "36|0")
	expect(t, db, `SELECT version() = 'BangDB ' || ?`, "1", Version)
	expect(t, db, `SELECT 'abc' REGEXP '^a.c$', 'abd' NOT REGEXP 'c$', NULL REGEXP 'a'`, "1|1|NULL")
	mustFail(t, db, `SELECT 'a' REGEXP '('`, "regexp")

	exec(t, db, `CREATE TABLE a (x INT, d DECIMAL(8, 2)); INSERT INTO a VALUES (10, 1.25), (20, 2.5), (NULL, NULL)`)
	expect(t, db, `SELECT median(x), variance(x), round(stddev(x), 3), bit_and(x), bit_or(x), bool_and(x > 0), bool_or(x > 15) FROM a`,
		"15|50|7.071|0|30|1|1")
	expect(t, db, `SELECT x::text || '!', d::int, d + 1, d = 1.25, d IN ('1.25') FROM a`, "10!|1|2.25|1|1;20!|2|3.50|0|0;NULL|NULL|NULL|NULL|NULL")
	expect(t, db, `SELECT sum(DISTINCT y) OVER (ORDER BY id) FROM (VALUES (1, 5), (2, 5), (3, 2)) AS v (id, y)`, "5;5;7")
	expect(t, db, `SELECT x FROM a ORDER BY x DESC FETCH FIRST 2 ROWS ONLY`, "20;10")
}

func TestUpdateDeleteLimit(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, x INT); INSERT INTO a VALUES (1, 5), (2, 3), (3, 4), (4, 1)`)
	expect(t, db, `UPDATE a SET x = 100 ORDER BY x DESC LIMIT 2 RETURNING id`, "1;3")
	expect(t, db, `SELECT * FROM a`, "1|100;2|3;3|100;4|1")
	if r := exec(t, db, `DELETE FROM a ORDER BY x LIMIT 1 OFFSET 1`); r.RowsAffected != 1 {
		t.Errorf("deleted %d rows", r.RowsAffected)
	}
	expect(t, db, `SELECT id FROM a`, "1;3;4")
	exec(t, db, `DELETE FROM a LIMIT 0; TRUNCATE TABLE a`)
	expect(t, db, `SELECT count(*) FROM a`, "0")
}

func TestAlterColumn(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, s TEXT); INSERT INTO a VALUES (1, 'x'), (2, NULL)`)
	mustFail(t, db, `ALTER TABLE a ALTER COLUMN s SET NOT NULL`, "NOT NULL constraint failed: a.s")
	exec(t, db, `UPDATE a SET s = 'y' WHERE id = 2; ALTER TABLE a ALTER COLUMN s SET NOT NULL`)
	mustFail(t, db, `INSERT INTO a (id) VALUES (3)`, "NOT NULL constraint failed: a.s")
	exec(t, db, `ALTER TABLE a ALTER COLUMN s SET DEFAULT 'def'; INSERT INTO a (id) VALUES (3)`)
	exec(t, db, `ALTER TABLE a ALTER COLUMN s DROP DEFAULT; ALTER TABLE a ALTER COLUMN s DROP NOT NULL; INSERT INTO a (id) VALUES (4)`)
	expect(t, db, `SELECT * FROM a`, "1|x;2|y;3|def;4|NULL")

	// The rows from before ADD COLUMN keep the default they were given.
	exec(t, db, `ALTER TABLE a ADD COLUMN n INT DEFAULT 5; ALTER TABLE a ALTER COLUMN n SET DEFAULT 6; INSERT INTO a (id) VALUES (5)`)
	expect(t, db, `SELECT id, n FROM a`, "1|5;2|5;3|5;4|5;5|6")
	exec(t, db, `ALTER TABLE a ALTER COLUMN n DROP DEFAULT; INSERT INTO a (id) VALUES (6)`)
	expect(t, db, `SELECT id, n FROM a WHERE id IN (1, 5, 6)`, "1|5;5|6;6|NULL")
	mustFail(t, db, `ALTER TABLE a ALTER COLUMN nosuch DROP DEFAULT`, "no such column")
	mustFail(t, db, `ALTER TABLE a ALTER COLUMN id DROP NOT NULL`, "")
}

func TestAddColumnConstraints(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE p (id INTEGER PRIMARY KEY); INSERT INTO p VALUES (1);
		CREATE TABLE a (id INTEGER PRIMARY KEY); INSERT INTO a VALUES (1), (2)`)
	exec(t, db, `ALTER TABLE a ADD COLUMN pid INT REFERENCES p ON DELETE CASCADE`)
	mustFail(t, db, `UPDATE a SET pid = 9`, "FOREIGN KEY")
	exec(t, db, `UPDATE a SET pid = 1 WHERE id = 1`)
	exec(t, db, `ALTER TABLE a ADD COLUMN u INT UNIQUE`)
	exec(t, db, `UPDATE a SET u = id`)
	mustFail(t, db, `UPDATE a SET u = 1`, "UNIQUE")
	mustFail(t, db, `ALTER TABLE a ADD COLUMN v INT UNIQUE DEFAULT 3`, "UNIQUE")
	exec(t, db, `ALTER TABLE a ADD COLUMN c INT DEFAULT 1 CHECK (c > 0)`)
	mustFail(t, db, `UPDATE a SET c = 0`, "CHECK")
	mustFail(t, db, `ALTER TABLE a ADD COLUMN bad INT DEFAULT 0 CHECK (bad > 0)`, "CHECK")
	exec(t, db, `ALTER TABLE a ADD COLUMN at TEXT DEFAULT (upper('now' || 1))`)
	exec(t, db, `DELETE FROM p`)
	expect(t, db, `SELECT * FROM a`, "2|NULL|2|1|NOW1")
}

func TestCreateOrReplaceView(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (x INT); INSERT INTO a VALUES (1);
		CREATE OR REPLACE VIEW w AS SELECT x AS n FROM a;
		CREATE OR REPLACE VIEW w AS SELECT x + 1 AS n, 'b' AS m FROM a`)
	expect(t, db, `SELECT * FROM w`, "2|b")
	mustFail(t, db, `CREATE OR REPLACE VIEW w AS SELECT nosuch FROM a`, "no such column")
	mustFail(t, db, `CREATE OR REPLACE VIEW a AS SELECT 1`, "already a table")
	expect(t, db, `SELECT * FROM w`, "2|b")
}

func TestIndexCollation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const rows = `INSERT OR REPLACE INTO a VALUES (1, 'B', 1), (2, 'a', 2), (3, 'b', 3), (4, 'A', 4), (5, NULL, 5)`
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, s TEXT, x INT); `+rows+`;
		CREATE INDEX a_s ON a (s COLLATE NOCASE, x)`)
	check := func() {
		t.Helper()
		expect(t, db, `EXPLAIN SELECT id FROM a WHERE s = 'B' COLLATE NOCASE AND x > 1`, "SEARCH a USING INDEX a_s RANGE (s=? AND x>?)")
		expect(t, db, `SELECT id FROM a WHERE s = 'B' COLLATE NOCASE AND x > 1`, "3")
		expect(t, db, `EXPLAIN SELECT id FROM a WHERE s = 'B'`, "SCAN a")
		expect(t, db, `SELECT id FROM a WHERE s = 'B'`, "1")
		expect(t, db, `EXPLAIN SELECT id FROM a ORDER BY s COLLATE NOCASE LIMIT 9`, "SCAN a USING INDEX a_s (ordered by index)")
		expect(t, db, `SELECT id FROM a ORDER BY s COLLATE NOCASE, x`, "5;2;4;1;3")
	}
	check()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(path); err != nil { // the catalog keeps the collation
		t.Fatal(err)
	}
	defer db.Close()
	if volatileStore() {
		exec(t, db, rows)
	}
	check()
	checkIntegrity(t, db)
}

func TestSavepointsInTx(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (x INT UNIQUE); INSERT INTO a VALUES (1)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	do := func(q string, ok bool) {
		t.Helper()
		if _, err := tx.Exec(q); (err == nil) != ok {
			t.Fatalf("%s: %v", q, err)
		}
	}
	do(`SAVEPOINT outer_sp; INSERT INTO a VALUES (2)`, true)
	do(`SAVEPOINT inner_sp; CREATE TABLE b (y INT); INSERT INTO b VALUES (1); CREATE INDEX a_i ON a (x DESC)`, true)
	do(`INSERT INTO a VALUES (2)`, false) // the transaction goes on
	do(`ROLLBACK TO inner_sp`, true)
	do(`SELECT * FROM b`, false)
	do(`INSERT INTO a VALUES (3); RELEASE outer_sp`, true)
	do(`ROLLBACK TO inner_sp`, false) // released with the outer one
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, db, `SELECT x FROM a ORDER BY x`, "1;2;3")
	expect(t, db, `SELECT name FROM sqlite_schema WHERE name IN ('b', 'a_i')`, "")
}

type longest struct{ s string }

func (l *longest) Step(args []any) error {
	s, ok := args[0].(string)
	if !ok && args[0] != nil {
		return errors.New("longest() takes text")
	}
	if len(s) > len(l.s) {
		l.s = s
	}
	return nil
}

func (l *longest) Result() (any, error) { return l.s, nil }

func TestUserFunctions(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, s TEXT); INSERT INTO a VALUES (1, 'Hello World'), (2, 'x'), (3, NULL)`)
	slug := func(args []any) (any, error) {
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return strings.ReplaceAll(strings.ToLower(s), " ", "-"), nil
	}
	if err := db.CreateFunction("slug", 1, slug); err != nil {
		t.Fatal(err)
	}
	expect(t, db, `SELECT Slug(s) FROM a WHERE slug(s) IS NOT 'x' ORDER BY id`, "hello-world;NULL")
	mustFail(t, db, `SELECT slug()`, "wrong number of arguments")
	// A cached plan does not keep the old function.
	if err := db.CreateFunction("slug", -1, func(args []any) (any, error) { return len(args), nil }); err != nil {
		t.Fatal(err)
	}
	expect(t, db, `SELECT Slug(s) FROM a WHERE slug(s) IS NOT 'x' ORDER BY id`, "1;1;1")
	expect(t, db, `SELECT slug(1, 2, 3)`, "3")

	boom := errors.New("boom")
	if err := db.CreateFunction("fails", 0, func([]any) (any, error) { return nil, boom }); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE a SET s = 'gone', id = id + fails()`); !errors.Is(err, boom) {
		t.Errorf("error of the function: %v", err)
	}
	expect(t, db, `SELECT count(*) FROM a WHERE s = 'gone'`, "0")

	// What is stored in the file must work without the application.
	for _, q := range []string{
		`CREATE INDEX i ON a (slug(s))`,
		`CREATE TABLE b (x TEXT CHECK (slug(x) <> ''))`,
		`CREATE TABLE b (x TEXT, y TEXT AS (slug(x)))`,
		`CREATE INDEX i ON a (id) WHERE slug(s) = 1`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("%s: no error", q)
		}
	}
	for _, name := range []string{"upper", "count", "row_number", "bad name", ""} {
		if err := db.CreateFunction(name, 1, slug); err == nil {
			t.Errorf("function %q was accepted", name)
		}
	}
	if err := db.CreateFunction("slug", 0, nil); err != nil {
		t.Fatal(err)
	}
	mustFail(t, db, `SELECT slug('a')`, "no such function")

	if err := db.CreateAggregate("longest", 1, func() Aggregate { return new(longest) }); err != nil {
		t.Fatal(err)
	}
	expect(t, db, `SELECT longest(s), longest(s) FILTER (WHERE id > 1), count(*) FROM a`, "Hello World|x|3")
	expect(t, db, `SELECT id, longest(s) FROM a GROUP BY id ORDER BY 2 DESC`, "2|x;1|Hello World;3|")
	expect(t, db, `SELECT id, longest(s) OVER (ORDER BY id DESC) FROM a ORDER BY id`, "1|Hello World;2|x;3|")
	mustFail(t, db, `SELECT longest(id) FROM a`, "takes text")
}

func TestUnsupportedSQL(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, x INT)`)
	// What does not work says so instead of doing something else.
	for q, want := range map[string]string{
		`ATTACH DATABASE 'x' AS y`:                       "unknown statement",
		`INSERT OR SKIP INTO a VALUES (1, 2)`:            "expected ROLLBACK, ABORT, FAIL, IGNORE or REPLACE",
		`PRAGMA foreign_keys = off`:                      "cannot be turned off",
		`PRAGMA nosuchpragma`:                            "pragma",
		`CREATE TABLE sqlite_x (a)`:                      "reserved",
		`SELECT x FROM a GROUP BY CUBE (x, ROLLUP (id))`: "can only contain expressions",
		`SELECT 'abc' + 1`:                               "arithmetic",
		`SELECT (SELECT 1, 2)`:                           "2 columns, expected 1",
		`SELECT (1, 2)`:                                  "",
	} {
		mustFail(t, db, q, want)
	}
}

func TestStatementTime(t *testing.T) {
	db := open(t)
	// 'now' is the same everywhere in a statement, and moves on between
	// statements although their plans are cached.
	exec(t, db, `CREATE TABLE a (x INT); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000) INSERT INTO a SELECT i FROM n`)
	const q = `SELECT count(DISTINCT strftime('%Y-%m-%d %H:%M:%f', 'now')), max(strftime('%Y-%m-%d %H:%M:%f', 'now')) FROM a`
	first := query(t, db, q)
	if !strings.HasPrefix(first, "1|") {
		t.Errorf("now changed within a statement: %s", first)
	}
	for i := 0; i < 1000; i++ {
		if query(t, db, q) != first {
			return
		}
	}
	t.Errorf("now stays at %s", first)
}

func TestReindex(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE a (id INTEGER PRIMARY KEY, s TEXT COLLATE NOCASE, x INT);
		CREATE INDEX a_s ON a (s); CREATE UNIQUE INDEX a_x ON a (abs(x)) WHERE x <> 0;
		INSERT INTO a VALUES (1, 'b', 1), (2, 'A', -2), (3, 'c', 0), (4, 'C', 0)`)
	exec(t, db, `REINDEX a_s; REINDEX a; REINDEX NOCASE; REINDEX`)
	mustFail(t, db, `REINDEX nosuch`, "nosuch")
	expect(t, db, `SELECT id FROM a WHERE s = 'C' ORDER BY id`, "3;4")
	expect(t, db, `SELECT id FROM a WHERE abs(x) = 2 AND x <> 0`, "2")
	if problems, err := db.IntegrityCheck(); err != nil || len(problems) > 0 {
		t.Errorf("integrity: %v %v", problems, err)
	}
	if err := db.Vacuum(context.Background()); err != nil {
		t.Fatal(err)
	}
}
