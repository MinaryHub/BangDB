package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/store"
	"github.com/knoxxr/bangdb/internal/value"
)

// ALTER TABLE. Most changes only touch the catalog; rows are rewritten when
// a column goes away, or when existing rows need a value that their
// column's constant default does not give.

// rewriteBatch is the number of rows rewriteRows holds in memory.
const rewriteBatch = 1024

// rewriteRows replaces every row of t by fn's result (nil: keep it). The
// indexes are not touched.
func (x *execCtx) rewriteRows(t *Table, fn func(rowid int64, row []any) ([]any, error)) error {
	type rec struct {
		rowid int64
		row   []any
	}
	for next := int64(store.MinRowid); ; {
		var batch []rec
		n := 0
		last := next
		err := x.scanRows(t, next, store.MaxRowid, false, func(rowid int64, row []any) (bool, error) {
			row, err := fn(rowid, row)
			if err != nil {
				return false, err
			}
			if row != nil {
				batch = append(batch, rec{rowid, row})
			}
			n, last = n+1, rowid
			return n < rewriteBatch, nil
		})
		if err != nil {
			return err
		}
		rows := x.rows(t)
		for _, r := range batch {
			if err := rows.Put(r.rowid, r.row); err != nil {
				return err
			}
			if err := x.v.SpillPoint(); err != nil {
				return err
			}
		}
		if n < rewriteBatch || last == store.MaxRowid {
			return nil
		}
		next = last + 1
	}
}

func (x *execCtx) isEmpty(t *Table) (bool, error) {
	empty := true
	err := x.scanAll(t, func(int64, []any) (bool, error) {
		empty = false
		return false, nil
	})
	return empty, err
}

func (x *execCtx) addColumn(st *sql.AlterTableAddColumn) error {
	t, err := x.table(st.Schema, st.Table)
	if err != nil {
		return err
	}
	def := st.Column
	if t.ColIndex(def.Name) >= 0 {
		return fmt.Errorf("bangdb: duplicate column name: %s", def.Name)
	}
	if def.PrimaryKey {
		return errors.New("bangdb: cannot add a PRIMARY KEY column")
	}
	col, err := columnFromDef(def)
	if err != nil {
		return err
	}
	empty, err := x.isEmpty(t)
	if err != nil {
		return err
	}
	lit, isLit := col.defExpr.(*sql.Literal)
	// Existing rows are read with the default if it is a constant.
	computed := col.Generated != "" || col.defExpr != nil && col.defConst == nil && !(isLit && lit.Value == nil)
	if col.NotNull && !empty && !computed && col.defConst == nil {
		return errors.New("bangdb: cannot add a NOT NULL column with default value NULL")
	}
	x.mutableCatalog(t.temp)
	in := x.cat.part(t.temp)
	t = in.table(t.Name)
	i := len(t.Columns)
	t.Columns = append(t.Columns, col)
	if err := t.setGenerated(i, def.Generated); err != nil {
		return err
	}
	if _, err := t.generatedOrder(); err != nil {
		return err
	}
	if err := t.configure(); err != nil {
		return err
	}
	if def.Check != nil {
		if err := t.addCheck(def.Check); err != nil {
			return err
		}
	}
	in.link()
	if !empty && (computed || def.Check != nil) {
		err := x.rewriteRows(t, func(_ int64, row []any) ([]any, error) {
			if computed {
				var v any
				var err error
				if gen := t.Columns[i].genFn; gen != nil {
					v, err = gen(&env{row: row})
				} else {
					v, err = x.defaultValue(t, i)
				}
				if err == nil {
					v, err = value.Coerce(v, col.Type)
				}
				if err != nil {
					return nil, fmt.Errorf("bangdb: column %s.%s: %w", t.Name, col.Name, trimBangdb(err))
				}
				if v == nil && col.NotNull {
					return nil, constraintErr("NOT NULL constraint failed: %s.%s", t.Name, col.Name)
				}
				row[i] = v
			}
			if def.Check != nil {
				if err := t.checkOne(len(t.checkFns)-1, row); err != nil {
					return nil, err
				}
			}
			if !computed {
				return nil, nil
			}
			return row, nil
		})
		if err != nil {
			return err
		}
	}
	if def.Unique {
		if err := x.addAutoIndex(t, []string{col.Name}, def.UniqueOr); err != nil {
			return err
		}
	}
	if def.References != nil {
		fk := *def.References
		fk.Columns = []string{col.Name}
		if err := x.buildForeignKeys(t, []sql.ForeignKey{fk}); err != nil {
			return err
		}
	}
	in.link()
	if def.References != nil && !empty && (computed || col.defConst != nil) {
		err := x.scanAll(t, func(_ int64, row []any) (bool, error) {
			err := x.checkRowParents(t, row)
			return err == nil, err
		})
		if err != nil {
			return err
		}
	}
	return x.saveTable(t)
}

// alterColumn runs ALTER TABLE t ALTER COLUMN c {SET | DROP} {NOT NULL |
// DEFAULT}.
func (x *execCtx) alterColumn(st *sql.AlterTableAlterColumn) error {
	t, err := x.table(st.Schema, st.Table)
	if err != nil {
		return err
	}
	i := t.ColIndex(st.Column)
	if i < 0 {
		return fmt.Errorf("bangdb: no such column: %s.%s", t.Name, st.Column)
	}
	col := t.Columns[i]
	switch st.Action {
	case "SET NOT NULL":
		err := x.scanAll(t, func(_ int64, row []any) (bool, error) {
			if row[i] == nil {
				return false, constraintErr("NOT NULL constraint failed: %s.%s", t.Name, col.Name)
			}
			return true, nil
		})
		if err != nil {
			return err
		}
		col.NotNull = true
	case "DROP NOT NULL":
		if col.PrimaryKey {
			return fmt.Errorf("bangdb: column %s.%s is in the PRIMARY KEY", t.Name, col.Name)
		}
		col.NotNull, col.NotNullOr = false, ""
	case "SET DEFAULT", "DROP DEFAULT":
		if col.Generated != "" {
			return fmt.Errorf("bangdb: generated column %s cannot have a DEFAULT", col.Name)
		}
		def := sql.ColumnDef{Name: col.Name, Type: col.DeclType}
		if st.Action == "SET DEFAULT" {
			def.Default = st.Value
		}
		c, err := columnFromDef(def)
		if err != nil {
			return err
		}
		if col.defConst != nil {
			// Rows from before the column was added are read with the old
			// default: store it.
			short := false
			err := x.rows(t).Scan(store.MinRowid, store.MaxRowid, false, func(_ int64, row []any) (bool, error) {
				short = len(row) <= i
				return !short, x.tick()
			})
			if err != nil {
				return err
			}
			if short {
				if err := x.rewriteRows(t, func(_ int64, row []any) ([]any, error) { return row, nil }); err != nil {
					return err
				}
			}
		}
		col.DefaultSQL, col.defExpr, col.defConst = c.DefaultSQL, c.defExpr, c.defConst
	default:
		return fmt.Errorf("bangdb: unsupported ALTER COLUMN %s", st.Action)
	}
	x.mutableCatalog(t.temp)
	in := x.cat.part(t.temp)
	t = in.table(t.Name)
	t.Columns[i] = col
	in.link()
	return x.save(t.temp, tableKey(t.Name), t)
}

// saveTable rewrites the catalog entries of t and its indexes.
func (x *execCtx) saveTable(t *Table) error {
	if err := x.save(t.temp, tableKey(t.Name), t); err != nil {
		return err
	}
	for _, ix := range t.indexes {
		if err := x.save(t.temp, indexKey(ix.Name), ix); err != nil {
			return err
		}
	}
	return nil
}

// mutableAround is mutableCatalog for t and everything that can name it.
func (x *execCtx) mutableAround(t *Table) {
	x.mutableCatalog(t.temp)
	if x.cat.temp != nil {
		x.mutableCatalog(true)
	}
}

func (x *execCtx) renameTable(st *sql.AlterTableRename) error {
	t, err := x.table(st.Schema, st.Table)
	if err != nil {
		return err
	}
	in := x.cat.part(t.temp)
	if in.table(st.NewName) != nil || in.view(st.NewName) != nil {
		return fmt.Errorf("bangdb: there is already a table or view named %s", st.NewName)
	}
	if err := reservedName(st.NewName); err != nil {
		return err
	}
	views := x.workingViews()
	x.mutableAround(t)
	in = x.cat.part(t.temp)
	t = in.table(t.Name)
	old := *t
	if err := x.forget(t.temp, tableKey(old.Name)); err != nil {
		return err
	}
	delete(in.tables, strings.ToLower(old.Name))
	t.Name = st.NewName
	in.tables[strings.ToLower(t.Name)] = t
	for _, ix := range t.indexes {
		ix.Table = t.Name
		if ix.Auto {
			// Keep automatic index names tied to the table name, so that a
			// new table with the old name can create its own.
			if err := x.forget(t.temp, indexKey(ix.Name)); err != nil {
				return err
			}
			delete(in.indexes, strings.ToLower(ix.Name))
			ix.Name = in.autoIndexName(t, ix.Columns)
			in.indexes[strings.ToLower(ix.Name)] = ix
		}
	}
	// Move the AUTOINCREMENT high-water mark.
	if hw, err := x.sequence(&old); err != nil {
		return err
	} else if hw > 0 {
		if err := x.dropSequence(&old); err != nil {
			return err
		}
		if err := x.recordSequence(t, hw); err != nil {
			return err
		}
	}
	x.tx.fkLater = slices.Clone(x.tx.fkLater) // savepoints keep the old one
	for i := range x.tx.fkLater {
		if c := &x.tx.fkLater[i]; c.temp == t.temp && strings.EqualFold(c.child, old.Name) {
			c.child = t.Name
		}
	}
	if id, ok := x.tx.rowids[old.key()]; ok {
		delete(x.tx.rowids, old.key())
		x.tx.rowids[t.key()] = id
	}
	// Foreign keys of other tables (and self references) follow the rename.
	for _, ref := range t.referencedBy {
		ref.fk.RefTable = t.Name
		if ref.child != t {
			if err := x.save(t.temp, tableKey(ref.child.Name), ref.child); err != nil {
				return err
			}
		}
	}
	in.link()
	if err := x.saveTable(t); err != nil {
		return err
	}
	return x.renameInSchema(rename{t: t, table: old.Name, old: old.Name, new: t.Name}, views)
}

func (x *execCtx) renameColumn(st *sql.AlterTableRenameColumn) error {
	t, err := x.table(st.Schema, st.Table)
	if err != nil {
		return err
	}
	i := t.ColIndex(st.Old)
	if i < 0 {
		return fmt.Errorf("bangdb: no such column: %s.%s", t.Name, st.Old)
	}
	if j := t.ColIndex(st.New); j >= 0 && j != i {
		return fmt.Errorf("bangdb: duplicate column name: %s", st.New)
	}
	views := x.workingViews()
	x.mutableAround(t)
	in := x.cat.part(t.temp)
	t = in.table(t.Name)
	old := t.Columns[i].Name
	t.Columns[i].Name = st.New
	for k, c := range t.PrimaryKey {
		if strings.EqualFold(c, old) {
			t.PrimaryKey[k] = st.New
		}
	}
	for k := range t.Columns {
		if g := t.Columns[k].Generated; g != "" {
			t.Columns[k].Generated = renameInExpr(g, old, st.New)
		}
	}
	for _, ix := range t.indexes {
		for k, c := range ix.Columns {
			if k < len(ix.Exprs) && ix.Exprs[k] != "" {
				ix.Exprs[k] = renameInExpr(ix.Exprs[k], old, st.New)
				ix.Columns[k] = ix.Exprs[k]
			} else if strings.EqualFold(c, old) {
				ix.Columns[k] = st.New
			}
		}
		if ix.Where != "" {
			ix.Where = renameInExpr(ix.Where, old, st.New)
		}
	}
	for k := range t.ForeignKeys {
		renameIn(t.ForeignKeys[k].Columns, old, st.New)
	}
	renameInChecks(t, old, st.New)
	for k, v := range t.StoreOptions { // e.g. a time-series table's time_column
		if strings.EqualFold(v, old) {
			t.StoreOptions[k] = st.New
		}
	}
	if err := t.configure(); err != nil {
		return err
	}
	for _, ref := range t.referencedBy {
		renameIn(ref.fk.RefColumns, old, st.New)
		if ref.child != t {
			if err := x.save(t.temp, tableKey(ref.child.Name), ref.child); err != nil {
				return err
			}
		}
	}
	in.link()
	if err := x.saveTable(t); err != nil {
		return err
	}
	return x.renameInSchema(rename{t: t, table: t.Name, column: true, old: old, new: st.New}, views)
}

// namesColumn reports whether tr lists a column of its table in UPDATE OF or
// uses it with NEW or OLD.
func (tr *Trigger) namesColumn(name string) bool {
	if tr.def != nil && slices.ContainsFunc(tr.def.Columns, func(c string) bool { return strings.EqualFold(c, name) }) {
		return true
	}
	ids, _ := sql.Idents(tr.SQL)
	for i := 1; i < len(ids); i++ {
		if row := ids[i-1]; strings.EqualFold(ids[i].Name, name) && (strings.EqualFold(row.Name, "NEW") || strings.EqualFold(row.Name, "OLD")) &&
			strings.TrimSpace(tr.SQL[row.End:ids[i].Start]) == "." {
			return true
		}
	}
	return false
}

func (x *execCtx) dropColumn(st *sql.AlterTableDropColumn) error {
	t, err := x.table(st.Schema, st.Table)
	if err != nil {
		return err
	}
	i := t.ColIndex(st.Column)
	if i < 0 {
		return fmt.Errorf("bangdb: no such column: %s.%s", t.Name, st.Column)
	}
	if len(t.Columns) == 1 {
		return fmt.Errorf("bangdb: cannot drop the only column of %s", t.Name)
	}
	if t.Columns[i].PrimaryKey {
		return fmt.Errorf("bangdb: cannot drop PRIMARY KEY column %s", t.Columns[i].Name)
	}
	if why := columnInUse(t, i); why != "" {
		return fmt.Errorf("bangdb: cannot drop column %s: %s", t.Columns[i].Name, why)
	}
	if t.storeCfg != nil { // the storage kind must accept the new columns
		tmp := *t
		tmp.Columns = append(t.Columns[:i:i], t.Columns[i+1:]...)
		if err := tmp.configure(); err != nil {
			return fmt.Errorf("bangdb: cannot drop column %s: %w", t.Columns[i].Name, err)
		}
	}
	for _, ix := range t.indexes {
		for _, c := range ix.cols {
			if c == i {
				if ix.Auto {
					return fmt.Errorf("bangdb: cannot drop UNIQUE column %s", t.Columns[i].Name)
				}
				return fmt.Errorf("bangdb: cannot drop column %s: it is used by index %s (drop the index first)", t.Columns[i].Name, ix.Name)
			}
		}
	}
	name := t.Columns[i].Name
	gone := rename{t: t, table: t.Name, column: true, old: name, new: "\x00"}
	for _, tr := range x.triggersNaming(gone) {
		text, err := x.renameInText(gone, tr.SQL, tr, tr.temp)
		if err == nil && text != tr.SQL || tr.on(t) && tr.namesColumn(name) {
			return fmt.Errorf("bangdb: cannot drop column %s: trigger %s uses it (drop the trigger first)", name, tr.Name)
		}
	}
	views := x.workingViews()
	err = x.rewriteRows(t, func(_ int64, row []any) ([]any, error) {
		return append(row[:i:i], row[i+1:]...), nil
	})
	if err != nil {
		return err
	}
	x.mutableCatalog(t.temp)
	in := x.cat.part(t.temp)
	t = in.table(t.Name)
	t.Columns = append(t.Columns[:i:i], t.Columns[i+1:]...)
	if t.RowidCol > i {
		t.RowidCol--
	}
	if err := t.configure(); err != nil { // the time column may have moved
		return err
	}
	in.link()
	if v, err := x.brokenView(views); err != nil {
		return fmt.Errorf("bangdb: cannot drop column %s: view %s %w (drop the view first)", name, v, err)
	}
	return x.saveTable(t)
}
