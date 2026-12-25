#!/usr/bin/env python3
"""Fill in the expected results of testdata/sqldiff/*.txt with SQLite.

    python3 scripts/sqldiff.py testdata/sqldiff/*.txt

TestSQLDiff runs the same statements with BangDB and compares the results, so
the files hold SQL whose meaning the two databases share. Each file starts
with an empty database. Its lines are

    # comment
    # max-rows 4         longer results are replaced by a checksum (default 40)
    # new database       go on with an empty database
    > SELECT ...         a statement; the rows are compared in order
    >~ SELECT ...        the same, but the rows are sorted first
    . FROM ...           a further line of the statement above
    1 | 'text' | NULL    a row of the result (written by this script)
    rows 40 md5 ...      a longer result (written by this script)
    error                the statement fails (written by this script)

Everything below a statement is replaced. Needs the sqlite3 module with SQLite
3.44 or later.
"""
import hashlib
import math
import sqlite3
import sys

def literal(v):
    if v is None:
        return "NULL"
    if isinstance(v, bytes):
        return "x'" + v.hex() + "'"
    if isinstance(v, str):
        return "'" + v.replace("\\", "\\\\").replace("\n", "\\n") + "'"
    if isinstance(v, float):
        if math.isinf(v):
            return "inf" if v > 0 else "-inf"
        s = "%.12g" % (v + 0.0)
        return s if "." in s or "e" in s else s + ".0"
    return str(v)


def run(db, sql, unordered, max_rows):
    try:
        rows = [" | ".join(map(literal, r)) for r in db.execute(sql)]
    except sqlite3.Error as e:
        if VERBOSE:
            print(f"{sql}\n    {e}", file=sys.stderr)
        return ["error"]
    if unordered:
        rows.sort(key=lambda s: s.encode())
    if len(rows) > max_rows:
        sum = hashlib.md5("\n".join(rows).encode()).hexdigest()
        return [f"rows {len(rows)} md5 {sum}"]
    return rows


def connect():
    db = sqlite3.connect(":memory:", isolation_level=None)
    db.execute("PRAGMA foreign_keys = on")
    return db


def fill(path):
    db = connect()
    out, stmt, max_rows = [], None, 40

    def flush():
        nonlocal stmt
        if stmt is not None:
            out.extend(run(db, *stmt, max_rows))
            stmt = None

    for line in open(path, encoding="utf-8").read().splitlines():
        if line.startswith(">"):
            flush()
            unordered = line.startswith(">~")
            stmt = (line[2 if unordered else 1:], unordered)
            out.append(line)
        elif line.startswith(". ") and stmt:
            stmt = (stmt[0] + "\n" + line[2:], stmt[1])
            out.append(line)
        elif line.startswith("#") or not line:
            flush()
            out.append(line)
            if line.startswith("# max-rows "):
                max_rows = int(line.split()[2])
            elif line == "# new database":
                db.close()
                db = connect()
    flush()
    with open(path, "w", encoding="utf-8") as f:
        f.write("\n".join(out).rstrip("\n") + "\n")


VERBOSE = "-v" in sys.argv
for p in sys.argv[1:]:
    if p != "-v":
        fill(p)
