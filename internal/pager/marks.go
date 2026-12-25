package pager

// Marks are nested savepoints that stay restorable while Savepoint and
// Restore undo single statements above them. Each has the undo log of what
// changed until the next mark; the log of the active savepoint is added to
// the last one when the next savepoint starts. A page keeps the first state
// a log recorded for it, so the logs grow with the pages changed, not with
// the number of changes.

type mark struct {
	hdr     Header
	undo    []undoEntry
	seen    map[uint32]struct{}
	objs    []objUndo
	objSeen map[uint32]struct{}
}

func (m *mark) add(undo []undoEntry, objs []objUndo) {
	for _, u := range undo {
		if _, ok := m.seen[u.pg]; !ok {
			m.seen[u.pg] = struct{}{}
			m.undo = append(m.undo, u)
		}
	}
	for _, u := range objs {
		if _, ok := m.objSeen[u.id]; !ok {
			m.objSeen[u.id] = struct{}{}
			m.objs = append(m.objs, u)
		}
	}
}

// foldUndo adds the active savepoint's log to the last mark: its changes
// are kept, but the mark can still undo them.
func (v *View) foldUndo() {
	if n := len(v.marks); n > 0 {
		v.marks[n-1].add(v.undo, v.objUndo)
	}
}

// Mark sets a mark at the current state and returns its number (counting
// from 0).
func (v *View) Mark() int {
	v.Savepoint() // folds the log so far into the previous mark
	v.marks = append(v.marks, mark{hdr: v.hdr, seen: map[uint32]struct{}{}, objSeen: map[uint32]struct{}{}})
	return len(v.marks) - 1
}

// RestoreMark returns the view to mark n and removes the marks after it.
func (v *View) RestoreMark(n int) {
	v.Savepoint()
	for i := len(v.marks) - 1; i >= n; i-- {
		v.undoPages(v.marks[i].undo)
		v.undoObjs(v.marks[i].objs)
	}
	v.hdr = v.marks[n].hdr
	v.marks[n] = mark{hdr: v.hdr, seen: map[uint32]struct{}{}, objSeen: map[uint32]struct{}{}}
	clear(v.marks[n+1:])
	v.marks = v.marks[:n+1]
}

// ReleaseMark removes mark n and those after it, keeping the changes.
func (v *View) ReleaseMark(n int) {
	v.Savepoint()
	for i := len(v.marks) - 1; i >= n && i > 0; i-- {
		v.marks[i-1].add(v.marks[i].undo, v.marks[i].objs)
	}
	clear(v.marks[n:])
	v.marks = v.marks[:n]
}
