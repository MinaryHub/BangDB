package engine

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/knoxxr/bangdb/internal/value"
)

// session holds what last_insert_rowid(), changes() and total_changes()
// report. Every Conn has its own; statements run on the DB itself share one.
type session struct {
	lastID, changes, total atomic.Int64
	recursive              atomic.Bool            // PRAGMA recursive_triggers
	temp                   atomic.Pointer[tempDB] // TEMP objects, or nil
}

// ---- functions of the application ----

// funcRegistry holds the SQL functions an application adds to its DB.
type funcRegistry struct {
	mu      sync.RWMutex
	scalars map[string]scalarFunc
	aggs    map[string]aggInfo
}

func (r *funcRegistry) scalar(name string) (scalarFunc, bool) {
	if r == nil {
		return scalarFunc{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.scalars[name]
	return f, ok
}

func (r *funcRegistry) aggregate(name string) (aggInfo, bool) {
	if r == nil {
		return aggInfo{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.aggs[name]
	return f, ok
}

// Aggregate computes one group of an application's aggregate function.
type Aggregate interface {
	// Step adds a row's arguments (nil, int64, float64, string, []byte or a
	// decimal). They must not be modified.
	Step(args []any) error
	// Result returns the value for the rows so far. As a window function it
	// may be called again after more steps.
	Result() (any, error)
}

// CreateFunction adds an SQL function to the open database (functions are
// not stored in the file). nArgs is its number of arguments, -1 for any.
//
// The arguments are nil, int64, float64, string, []byte or a decimal and
// must not be modified; fn may return any type that a parameter may have. It
// must be safe for concurrent use. A function cannot replace a built-in one,
// and it cannot be used in CHECK constraints, generated columns and indexes,
// which have to work without the application.
func (db *DB) CreateFunction(name string, nArgs int, fn func(args []any) (any, error)) error {
	key, err := functionName(name, nArgs)
	if err != nil {
		return err
	}
	db.funcs.mu.Lock()
	defer db.funcs.mu.Unlock()
	if fn == nil {
		delete(db.funcs.scalars, key)
	} else {
		if db.funcs.scalars == nil {
			db.funcs.scalars = map[string]scalarFunc{}
		}
		delete(db.funcs.aggs, key)
		db.funcs.scalars[key] = scalarFunc{max(nArgs, 0), nArgs, func(a []any) (any, error) {
			v, err := fn(a)
			if err != nil {
				return nil, fmt.Errorf("bangdb: %s(): %w", strings.ToLower(key), err)
			}
			return normalizeResult(key, v)
		}, nil}
	}
	db.plans.clear()
	return nil
}

// CreateAggregate adds an aggregate function, which also works as a window
// function: start begins the computation of a group. See CreateFunction for
// the arguments and the rules.
func (db *DB) CreateAggregate(name string, nArgs int, start func() Aggregate) error {
	key, err := functionName(name, nArgs)
	if err != nil {
		return err
	}
	db.funcs.mu.Lock()
	defer db.funcs.mu.Unlock()
	if start == nil {
		delete(db.funcs.aggs, key)
	} else {
		if db.funcs.aggs == nil {
			db.funcs.aggs = map[string]aggInfo{}
		}
		delete(db.funcs.scalars, key)
		db.funcs.aggs[key] = aggInfo{max(nArgs, 0), nArgs, true, func(*aggSpec) accumulator { return &userAcc{key, start()} }}
	}
	db.plans.clear()
	return nil
}

func functionName(name string, nArgs int) (string, error) {
	key := strings.ToUpper(name)
	if !isIdent(name) || nArgs < -1 {
		return "", fmt.Errorf("bangdb: invalid function name or argument count: %s, %d", name, nArgs)
	}
	if isBuiltinFunc(key) {
		return "", fmt.Errorf("bangdb: %s() is a built-in function and cannot be replaced", name)
	}
	return key, nil
}

func isBuiltinFunc(name string) bool {
	_, scalar := scalarFuncs[name]
	_, context := contextFuncs[name]
	_, window := windowArgs[name]
	return scalar || context || window || isAggregateName(name) || name == "CAST" || name == "RAISE" || name == "GROUPING"
}

// functionList returns the rows of PRAGMA function_list: name, type (s, w or
// a) and number of arguments (-1: any) of every function.
func (x *execCtx) functionList() [][]any {
	var out [][]any
	add := func(name, typ string, min, max int) {
		if min != max {
			max = -1
		}
		out = append(out, []any{strings.ToLower(name), typ, int64(max)})
	}
	for name, f := range scalarFuncs {
		add(name, "s", f.minArgs, f.maxArgs)
	}
	for name := range contextFuncs {
		switch {
		case strings.HasPrefix(name, "CURRENT_"), name == "NOW", name == "CHANGES", name == "TOTAL_CHANGES", name == "LAST_INSERT_ROWID":
			add(name, "s", 0, 0)
		case name == "NULLIF", name == "TIMEDIFF":
			add(name, "s", 2, 2)
		default:
			add(name, "s", 0, -1)
		}
	}
	for name, n := range windowArgs {
		add(name, "w", n[0], n[1])
	}
	for name, f := range aggregates {
		add(name, "a", f.min, f.max)
	}
	if r := x.funcs; r != nil {
		r.mu.RLock()
		defer r.mu.RUnlock()
		for name, f := range r.scalars {
			add(name, "s", f.minArgs, f.maxArgs)
		}
		for name, f := range r.aggs {
			add(name, "a", f.min, f.max)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i][0].(string), out[j][0].(string); a != b {
			return a < b
		}
		return out[i][1].(string) < out[j][1].(string)
	})
	return out
}

func normalizeResult(name string, v any) (any, error) {
	n, err := value.Normalize(v)
	if err != nil {
		return nil, fmt.Errorf("bangdb: result of %s(): %w", strings.ToLower(name), err)
	}
	return n, nil
}

type userAcc struct {
	name string
	agg  Aggregate
}

func (a *userAcc) step(args []any) error {
	if err := a.agg.Step(append([]any(nil), args...)); err != nil { // it may keep them
		return fmt.Errorf("bangdb: %s(): %w", strings.ToLower(a.name), err)
	}
	return nil
}

func (a *userAcc) result() (any, error) {
	v, err := a.agg.Result()
	if err != nil {
		return nil, fmt.Errorf("bangdb: %s(): %w", strings.ToLower(a.name), err)
	}
	return normalizeResult(a.name, v)
}
