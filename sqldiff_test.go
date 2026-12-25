package bangdb

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/knoxxr/bangdb/internal/engine"
)

// TestSQLDiff compares the results of testdata/sqldiff/*.txt with those of
// SQLite, which scripts/sqldiff.py has written into the files (the format is
// described there). BANGDB_SQLDIFF names another directory to run.
func TestSQLDiff(t *testing.T) {
	dir := "testdata/sqldiff"
	if d := os.Getenv("BANGDB_SQLDIFF"); d != "" {
		dir = d
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.txt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files in %s (%v)", dir, err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".txt"), func(t *testing.T) {
			t.Parallel()
			runSQLDiff(t, file)
		})
	}
}

func runSQLDiff(t *testing.T, file string) {
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	c := open(t).Engine().Conn()
	defer func() { c.Close() }()

	var stmt []string
	var want []string
	line, unordered, failed, maxRows := 0, false, 0, 40
	check := func() {
		if stmt == nil || failed > 20 {
			return
		}
		q := strings.Join(stmt, "\n")
		got, err := sqlDiffRows(c, q, unordered, maxRows)
		if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
			failed++
			t.Errorf("%s:%d: %s\n got (%v):\n%s\n SQLite:\n%s", file, line, q, err, g, w)
		}
		stmt, want = nil, nil
	}
	integrity := func() {
		r, err := c.Exec("PRAGMA integrity_check")
		if err != nil || len(r.Rows) != 1 || r.Rows[0][0] != "ok" {
			t.Errorf("%s: integrity_check before line %d: %v %v", file, line, r.Rows, err)
		}
	}
	for i, l := range strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, ">"):
			check()
			line = i + 1
			unordered = strings.HasPrefix(l, ">~")
			stmt = []string{strings.TrimLeft(l, ">~ ")}
		case strings.HasPrefix(l, ". ") && stmt != nil:
			stmt = append(stmt, l[2:])
		case l == "" || l[0] == '#':
			check()
			fmt.Sscanf(l, "# max-rows %d", &maxRows)
			if l == "# new database" {
				integrity()
				c.Close()
				c = open(t).Engine().Conn()
			}
		default:
			want = append(want, l)
		}
	}
	check()
	integrity()
}

func sqlDiffRows(c *engine.Conn, q string, unordered bool, maxRows int) ([]string, error) {
	r, err := c.ExecContext(context.Background(), q)
	if err != nil {
		return []string{"error"}, err
	}
	var rows []string
	for _, row := range r.Rows {
		vals := make([]string, len(row))
		for i, v := range row {
			vals[i] = sqlDiffValue(v)
		}
		rows = append(rows, strings.Join(vals, " | "))
	}
	if unordered {
		sort.Strings(rows)
	}
	if len(rows) > maxRows {
		sum := md5.Sum([]byte(strings.Join(rows, "\n")))
		return []string{fmt.Sprintf("rows %d md5 %s", len(rows), hex.EncodeToString(sum[:]))}, nil
	}
	return rows, nil
}

func sqlDiffValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return "x'" + hex.EncodeToString(x) + "'"
	case string:
		return "'" + strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(x) + "'"
	case float64:
		switch {
		case math.IsInf(x, 1):
			return "inf"
		case math.IsInf(x, -1):
			return "-inf"
		}
		s := fmt.Sprintf("%.12g", x+0)
		if !strings.ContainsAny(s, ".e") {
			s += ".0"
		}
		return s
	}
	return fmt.Sprint(v)
}
