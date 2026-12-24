package bangdb

import (
	"errors"
	"strings"
	"testing"
)

func TestAlterTable(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE people (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE, nick TEXT, age INT, note TEXT);
		CREATE INDEX people_age ON people (age);
		INSERT INTO people (name, nick, age, note) VALUES ('kim', 'k', 30, 'a'), ('lee', 'l', 40, 'b')`)

	// DROP COLUMN rewrites rows; indexes keep working.
	exec(t, db, `ALTER TABLE people DROP COLUMN note`)
	expect(t, db, `SELECT * FROM people ORDER BY id`, "1|kim|k|30;2|lee|l|40")
	expect(t, db, `SELECT name FROM people WHERE age = 40`, "lee")
	for _, q := range []string{
		`ALTER TABLE people DROP COLUMN id`,   // primary key
		`ALTER TABLE people DROP COLUMN name`, // UNIQUE
		`ALTER TABLE people DROP COLUMN age`,  // used by an index
		`ALTER TABLE people DROP COLUMN nope`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("%s: expected error", q)
		}
	}

	// RENAME COLUMN keeps indexes and constraints.
	exec(t, db, `ALTER TABLE people RENAME COLUMN age TO years; ALTER TABLE people RENAME nick TO alias`)
	expect(t, db, `SELECT name, years, alias FROM people WHERE years > 35`, "lee|40|l")
	if _, err := db.Exec(`INSERT INTO people (name) VALUES ('kim')`); !errors.Is(err, ErrConstraint) {
		t.Fatalf("UNIQUE lost after rename: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE people RENAME COLUMN years TO name`); err == nil {
		t.Fatal("rename onto an existing column must fail")
	}

	// RENAME TO moves everything, including automatic indexes and the
	// AUTOINCREMENT high-water mark.
	exec(t, db, `DELETE FROM people WHERE id = 2`)
	exec(t, db, `ALTER TABLE people RENAME TO persons`)
	if _, err := db.Query(`SELECT * FROM people`); err == nil {
		t.Fatal("old name still resolves")
	}
	if r := exec(t, db, `INSERT INTO persons (name, years) VALUES ('park', 20)`); r.LastInsertID != 3 {
		t.Fatalf("AUTOINCREMENT after rename: %d", r.LastInsertID)
	}
	expect(t, db, `SELECT name FROM persons WHERE name = 'park'`, "park")
	// The old name can be reused with its own constraints.
	exec(t, db, `CREATE TABLE people (name TEXT UNIQUE)`)
	exec(t, db, `INSERT INTO people VALUES ('kim')`)
	if _, err := db.Exec(`INSERT INTO people VALUES ('kim')`); !errors.Is(err, ErrConstraint) {
		t.Fatalf("UNIQUE on the reused table name: %v", err)
	}
	schema := db.Engine().Catalog().Describe("persons")
	if !strings.Contains(schema, "years INT") || strings.Contains(schema, "note") {
		t.Fatalf("schema:\n%s", schema)
	}
}

func TestRenameInViewsAndTriggers(t *testing.T) {
	db := open(t)
	exec(t, db, `CREATE TABLE q (id INTEGER PRIMARY KEY, a INT); CREATE TABLE other (id INT, b INT);
		INSERT INTO q VALUES (1, 5);
		CREATE VIEW v AS SELECT a, a * 2 AS twice FROM q ORDER BY a;
		CREATE VIEW star AS SELECT * FROM q;
		CREATE VIEW joined AS SELECT q.id, other.b FROM q LEFT JOIN other ON other.id = q.id`)
	// The columns of a view keep their names.
	exec(t, db, `ALTER TABLE q RENAME COLUMN a TO aa`)
	expect(t, db, `SELECT a, twice FROM v`, "5|10")
	expect(t, db, `SELECT aa FROM star`, "5")
	exec(t, db, `ALTER TABLE q RENAME TO qq`)
	expect(t, db, `SELECT a, twice FROM v`, "5|10")
	expect(t, db, `SELECT * FROM joined`, "1|NULL")

	// Where the meaning is not certain, nothing changes.
	mustFail(t, db, `ALTER TABLE qq RENAME COLUMN id TO key_id`, "view joined also uses other, which has a column id")
	mustFail(t, db, `ALTER TABLE qq RENAME COLUMN aa TO twice`, "already uses the name twice")
	expect(t, db, `SELECT id FROM qq`, "1")

	exec(t, db, `CREATE VIEW on_star AS SELECT aa FROM star`)
	mustFail(t, db, `ALTER TABLE qq RENAME COLUMN aa TO a3`, "no longer work")
	exec(t, db, `DROP VIEW on_star; CREATE TRIGGER tr AFTER INSERT ON qq BEGIN UPDATE other SET b = NEW.aa; END`)
	mustFail(t, db, `ALTER TABLE qq DROP COLUMN aa`, "trigger tr uses it")
	exec(t, db, `INSERT INTO other VALUES (1, 0); ALTER TABLE qq RENAME COLUMN aa TO a4; INSERT INTO qq VALUES (2, 7)`)
	expect(t, db, `SELECT b FROM other`, "7")
	exec(t, db, `DROP TRIGGER tr`)
	mustFail(t, db, `ALTER TABLE qq DROP COLUMN a4`, "view v would no longer work")

	// The usual way to change a table: the new one takes the old name.
	exec(t, db, `CREATE TABLE next (id INTEGER PRIMARY KEY, a4 TEXT); INSERT INTO next SELECT * FROM qq; DROP TABLE qq; ALTER TABLE next RENAME TO qq`)
	expect(t, db, `SELECT a, twice FROM v`, "5|10;7|14")
}

// Undoing a rename also undoes it for the foreign keys that COMMIT checks.
func TestUndoneRenameKeepsDeferredChecks(t *testing.T) {
	for name, undone := range map[string]string{
		"savepoint": `SAVEPOINT s; ALTER TABLE c RENAME TO c2; ROLLBACK TO s`,
		"nested":    `SAVEPOINT s; SAVEPOINT s2; ALTER TABLE c RENAME TO c2; RELEASE s2; ROLLBACK TO s; INSERT INTO p VALUES (1)`,
		"kept":      `ALTER TABLE c RENAME TO c2; SAVEPOINT s; ALTER TABLE c2 RENAME TO c3; ROLLBACK TO s`,
		"failed":    `ALTER TABLE c RENAME TO id`, // the view uses that name
	} {
		db := open(t)
		exec(t, db, `CREATE TABLE p (id INTEGER PRIMARY KEY);
			CREATE TABLE c (id INTEGER PRIMARY KEY, pid INT REFERENCES p DEFERRABLE INITIALLY DEFERRED);
			CREATE VIEW v AS SELECT id FROM c`)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO c VALUES (1, 7)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(undone); (err != nil) != (name == "failed") {
			t.Fatalf("%s: %v", name, err)
		}
		if err := tx.Commit(); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Errorf("%s: a missing parent was committed: %v", name, err)
		}
		expect(t, db, `SELECT count(*) FROM c`, "0")
	}
}
