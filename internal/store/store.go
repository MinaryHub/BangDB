// Package store defines how the engine stores table rows and index entries,
// so that storage structures other than the B+tree (an in-memory row store,
// time-series chunks) can be added without changing the executor.
//
// A store kind creates, opens and drops the stores of a table and of its
// indexes, each identified by a root page number recorded in the catalog.
// A durable kind keeps the data in pager pages, so it shares the pager's
// transactions, snapshots, WAL, checkpoints, backups and physical
// replication; the integrity check and VACUUM read those pages as B+trees.
// A volatile kind keeps the data in pager object slots keyed by the root
// page (see pager.View.Obj): it follows the same transactions, snapshots and
// savepoints, but lives only as long as the open database.
//
// The executor only uses these interfaces for row and index access.
package store

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/knoxxr/bangdb/internal/pager"
)

// MinRowid and MaxRowid bound rowid ranges.
const (
	MinRowid = math.MinInt64
	MaxRowid = math.MaxInt64
)

// TableStore holds the rows of one table, keyed by rowid. Rows are slices of
// engine values (nil, int64, float64, string, []byte); a store returns rows
// as they were written (the engine fills in columns added later).
type TableStore interface {
	// Get returns the row with the given rowid.
	Get(rowid int64) ([]any, bool, error)
	// Put inserts or replaces a row.
	Put(rowid int64, row []any) error
	// Delete removes a row and reports whether it existed.
	Delete(rowid int64) (bool, error)
	// Scan visits the rows with lo <= rowid <= hi in ascending (or, with
	// desc, descending) rowid order until fn returns false or an error.
	Scan(lo, hi int64, desc bool, fn func(rowid int64, row []any) (bool, error)) error
	// Last returns the largest rowid.
	Last() (int64, bool, error)
	// EstimateRows returns an approximate row count, cheaply.
	EstimateRows() (int64, error)
}

// IndexStore holds the entries of one secondary index: byte keys (the
// order-preserving encoding of the indexed values followed by the rowid)
// without values, in byte order.
type IndexStore interface {
	Put(key []byte) error
	Delete(key []byte) (bool, error)
	// Seek returns an iterator over the keys >= start, ascending.
	Seek(start []byte) Iter
	// SeekReverse returns an iterator over the keys <= upper (nil = all),
	// descending.
	SeekReverse(upper []byte) Iter
	EstimateRows() (int64, error)
}

// Iter iterates over index keys. Key's result is valid until Next.
type Iter interface {
	Valid() bool
	Key() []byte
	Next()
	Err() error
}

// Kind is a way of storing tables.
type Kind interface {
	// Name is the identifier recorded in the catalog ("" is the default).
	Name() string
	// Create allocates an empty table store and returns its root page.
	Create(v *pager.View) (uint32, error)
	// Open returns the table store rooted at root, operating in v.
	Open(v *pager.View, root uint32) TableStore
	// Drop frees every page of the store.
	Drop(v *pager.View, root uint32) error
	// CreateIndex, OpenIndex and DropIndex do the same for the indexes of
	// tables of this kind.
	CreateIndex(v *pager.View) (uint32, error)
	OpenIndex(v *pager.View, root uint32) IndexStore
	DropIndex(v *pager.View, root uint32) error
	// Volatile reports whether the data lives outside the pages.
	Volatile() bool
}

var (
	mu    sync.RWMutex
	kinds = map[string]Kind{}
)

// Register makes a kind available by name. It panics on duplicates.
func Register(k Kind) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := kinds[k.Name()]; dup {
		panic(fmt.Sprintf("store: kind %q registered twice", k.Name()))
	}
	kinds[k.Name()] = k
}

// ErrUnknownKind is returned for a kind name that is not registered.
var ErrUnknownKind = errors.New("unknown storage kind")

// Lookup returns the kind registered under name ("" = the B+tree row store).
func Lookup(name string) (Kind, error) {
	mu.RLock()
	defer mu.RUnlock()
	k, ok := kinds[name]
	if !ok {
		return nil, fmt.Errorf("bangdb: %w %q", ErrUnknownKind, name)
	}
	return k, nil
}

// Kinds returns the registered kind names, sorted.
func Kinds() []string {
	mu.RLock()
	defer mu.RUnlock()
	var out []string
	for n := range kinds {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ---- optional capabilities ----

// TableSpec describes a table to a ConfigurableKind.
type TableSpec struct {
	Columns []ColumnSpec
	// RowidColumn is the INTEGER PRIMARY KEY column, or -1.
	RowidColumn int
	Options     map[string]string // CREATE TABLE ... USING kind WITH (...)
}

// ColumnSpec describes a column: Type is INTEGER, REAL, TEXT, BLOB or ANY.
type ColumnSpec struct {
	Name    string
	Type    string
	NotNull bool
}

// ConfigurableKind is a kind whose stores depend on the table definition
// and options. Configure validates them (at CREATE TABLE, on schema changes
// and when the catalog is loaded) and returns the configuration passed to
// OpenConfigured.
type ConfigurableKind interface {
	Kind
	Configure(spec TableSpec) (any, error)
	OpenConfigured(v *pager.View, root uint32, cfg any) TableStore
}

// ColumnReader is a table store that can read some columns of its rows,
// without the cost of the others.
type ColumnReader interface {
	// GetCols is Get for the columns marked in want, which are stored in
	// dst; want may be shorter than dst. n is the number of columns that the
	// stored row has.
	GetCols(rowid int64, dst []any, want []bool) (n int, ok bool, err error)
	// ScanCols is Scan in the same way: every row is stored in dst.
	ScanCols(lo, hi int64, desc bool, dst []any, want []bool, fn func(rowid int64, n int) (bool, error)) error
}

// RowidAssigner is a table store that chooses the rowid of new rows (from
// their values) instead of taking the next free one.
type RowidAssigner interface {
	AssignRowid(row []any) (int64, error)
}

// TimeKeyer is a table store whose rowid order is the order of a time
// column, so that conditions on that column become rowid ranges.
type TimeKeyer interface {
	// TimeColumn returns the time column's position.
	TimeColumn() int
	// RowidRange converts bounds on the time column (nil = unbounded) to an
	// inclusive rowid range. ok is false if a bound cannot be converted
	// (then the caller scans everything and filters).
	RowidRange(lo any, loInc bool, hi any, hiInc bool) (from, to int64, ok bool)
}

// RangeDeleter is a table store that can delete a rowid range at once.
type RangeDeleter interface {
	DeleteRange(lo, hi int64) (int64, error)
}
