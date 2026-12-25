package engine

import (
	"fmt"
	"slices"
	"strings"
)

// SAVEPOINT name, RELEASE name and ROLLBACK TO name. Savepoints nest; a name
// used twice means the later one. As in SQLite, SAVEPOINT outside a
// transaction starts one that ends when that savepoint is released.

// savepoint is the state of a transaction to which ROLLBACK TO returns (the
// pages are in the view's mark with the same position).
type savepoint struct {
	name    string
	cat     *Catalog
	rowids  map[string]int64
	fkLater []fkCheck
}

func copyRowids(m map[string]int64) map[string]int64 {
	c := make(map[string]int64, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (tx *Tx) savepoint(name string) {
	tx.v.Mark()
	if tx.tv != nil {
		tx.tv.Mark()
	}
	tx.saves = append(tx.saves, savepoint{name, tx.cat, copyRowids(tx.rowids), slices.Clip(tx.fkLater)})
}

func (tx *Tx) findSavepoint(name string) (int, error) {
	for i := len(tx.saves) - 1; i >= 0; i-- {
		if strings.EqualFold(tx.saves[i].name, name) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("bangdb: no such savepoint: %s", name)
}

func (tx *Tx) rollbackTo(name string) error {
	i, err := tx.findSavepoint(name)
	if err != nil {
		return err
	}
	tx.v.RestoreMark(i)
	if tx.tv != nil {
		tx.tv.RestoreMark(i)
	}
	s := tx.saves[i]
	tx.cat, tx.rowids, tx.fkLater = s.cat, copyRowids(s.rowids), s.fkLater
	tx.saves = tx.saves[:i+1]
	return nil
}

func (tx *Tx) release(name string) error {
	i, err := tx.findSavepoint(name)
	if err != nil {
		return err
	}
	tx.v.ReleaseMark(i)
	if tx.tv != nil {
		tx.tv.ReleaseMark(i)
	}
	tx.saves = tx.saves[:i]
	return nil
}
