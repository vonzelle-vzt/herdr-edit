// =============================================================================
// File: internal/editor/undo.go
// Author: Spicer Matthews <spicer@cloudmanic.com>
// Created: 2026-04-30
// Copyright: 2026 Cloudmanic, LLC. All rights reserved.
// =============================================================================

// undo.go gives every Tab a per-tab snapshot-based undo history plus a
// one-shot "revert to original" hatch.
//
// The model is intentionally simple: each entry is a full copy of the
// buffer's lines plus the cursor / anchor at the moment the snapshot was
// taken. That uses more memory than an operation log but keeps the code
// small enough to reason about and is plenty fast for the file sizes a
// terminal editor opens. The stack is FIFO-capped so a runaway typing
// session can't grow it forever.
//
// Coalescing — every typed rune doesn't get its own entry. Consecutive
// inserts of the same kind (typing, backspace, delete) inside a 500ms
// window collapse into a single undo step, so undoing a 50-character
// word is one click, not 50. Anything structural — pasting, hitting
// Enter, deleting a selection, an explicit cursor move — closes the
// current group so the next mutation starts a fresh entry.

package editor

import (
	"time"
	"unsafe"
)

// maxUndoEntries caps the per-tab stack depth. 500 is generous enough
// that typical editing sessions never hit the wall; once we do, the
// oldest entry is dropped (FIFO) so the user can still undo a long
// way back without unbounded memory growth.
const maxUndoEntries = 500

// undoHistoryBudgetBytes is applied independently to undo and redo. This
// preserves recent steps in either direction without one stack evicting the
// other. On 64-bit targets, 500 snapshots of 5,000 lines need about 40 MB
// in string headers; 64 MiB leaves room for the original text of the newest
// snapshot and incremental edits. undoOriginal is outside either stack.
const undoHistoryBudgetBytes = 64 << 20

const undoStringHeaderBytes = int64(unsafe.Sizeof(""))

// undoCoalesceWindow is the inactivity gap that closes a coalescing
// group. 500ms feels right — pause-and-think between words almost
// always lasts longer than this, while a typing burst lands well inside.
const undoCoalesceWindow = 500 * time.Millisecond

// undoGroup tags each snapshot with the kind of operation that produced
// it so consecutive ops of the same kind can be merged. Anything labelled
// undoGroupStructural never coalesces — it's the explicit "this is its
// own undo step" signal.
type undoGroup int

const (
	undoGroupNone       undoGroup = iota // no recent op — next push always lands.
	undoGroupTyping                      // a printable rune was inserted.
	undoGroupBackspace                   // a single char was removed before the cursor.
	undoGroupDelete                      // a single char was removed after the cursor.
	undoGroupStructural                  // paste, Enter, delete-selection, etc.
)

// snapshot captures everything needed to reproduce the editor's content
// state at a moment in time. We don't include scroll position — undo is
// about *what* was in the buffer, not where the user happened to be
// looking — but cursor + anchor are part of the user's state.
//
// Marks rides along for the same reason cursor/anchor do: a breakpoint's
// LINE is part of what "this version of the buffer" means, and shiftMarks /
// dropMarksIn only ever renumber marks forward through live edits — they
// have no way to know an Undo just rewound the buffer out from under them.
// Without this, undoing a delete that killed a marked line would restore the
// text but leave the breakpoint gone, or undoing an insert would leave it
// sitting a few lines too low. persist.go's persistedSnapshot deliberately
// stays a separate type, so this field never touches the on-disk format.
type snapshot struct {
	Lines         []string
	Cursor        Position
	Anchor        Position
	Marks         map[int]Mark
	retainedBytes int64
}

// captureSnapshot returns a deep copy of the current buffer state so a
// later mutation can't bleed into history.
func (t *Tab) captureSnapshot() snapshot {
	if t.Buffer == nil {
		return snapshot{Cursor: t.Cursor, Anchor: t.Anchor, Marks: copyMarks(t.Marks)}
	}
	lines := make([]string, len(t.Buffer.Lines))
	copy(lines, t.Buffer.Lines)
	return snapshot{Lines: lines, Cursor: t.Cursor, Anchor: t.Anchor, Marks: copyMarks(t.Marks)}
}

// applySnapshot replaces the buffer with s. It also re-copies the lines
// so the live buffer doesn't share storage with the history entry —
// otherwise the next edit would silently rewrite the past. Marks are
// replaced wholesale (not shifted) since s.Marks already reflects exactly
// where they belonged in that version of the buffer.
func (t *Tab) applySnapshot(s snapshot) {
	lines := make([]string, len(s.Lines))
	copy(lines, s.Lines)
	if t.Buffer == nil {
		t.Buffer = NewBuffer("")
	}
	t.Buffer.Lines = lines
	t.Buffer.Touch() // a restore is an edit: the LSP sync and highlight memo key off Version
	t.Cursor = s.Cursor
	t.Anchor = s.Anchor
	t.Marks = copyMarks(s.Marks)
	t.cursorMoved = true
	t.StyleStale = true
	// 🔴 Conflicts is DERIVED from the restored lines, not carried in the
	// snapshot — GitUnmerged is git's verdict and an undo cannot change it.
	// Without this line, undoing a resolution puts the markers back in the
	// buffer while the region cache stays empty, so the gutter glyphs, the
	// body tint and the entire conflict menu group disappear until the next
	// ten-second git tick happens to rebuild them. A no-op on every tab git
	// has not called unmerged.
	t.RescanConflicts()
}

// initUndo seeds the original-state snapshot used by RevertFile. Called
// from NewTab and Reload — both moments where the buffer is now "what's
// on disk" and any prior history is meaningless.
func (t *Tab) initUndo() {
	t.undoOriginal = t.captureSnapshot()
	t.undoStack = nil
	t.redoStack = nil
	t.lastUndoGroup = undoGroupNone
}

// pushUndo records the *current* state on the undo stack so the caller
// can mutate freely afterwards. group selects coalescing behavior — a
// typing push within undoCoalesceWindow of another typing push is a
// no-op, while undoGroupStructural always creates a new entry. Any new
// edit invalidates the redo stack.
func (t *Tab) pushUndo(group undoGroup) {
	if t.canCoalesce(group) {
		t.lastUndoAt = time.Now() // extend the window
		return
	}
	t.undoStack = appendHistory(t.undoStack, t.captureSnapshot())
	t.redoStack = nil
	t.lastUndoGroup = group
	t.lastUndoAt = time.Now()
}

// snapshotBytes charges the snapshot record, the backing array of string
// headers, and len(line) for every line whose exact byte span is absent from
// the next-newer entry in stack order. The newest entry pays for all text.
// This is an estimate: it excludes mark maps, allocator rounding, and bytes
// outside line spans in larger backing strings. It can count a span again
// when it is shared only with a non-neighbour or repeated within a snapshot.
func snapshotBytes(s snapshot, newer []string) int64 {
	bytes := int64(unsafe.Sizeof(s)) + int64(cap(s.Lines))*undoStringHeaderBytes
	lines := s.Lines
	fullNeighbour := newer
	// Skip aligned shared spans first so inserting or deleting a line in
	// a large buffer usually needs no allocation for tracking text.
	for len(lines) > 0 && len(newer) > 0 && sameLineStorage(lines[0], newer[0]) {
		lines = lines[1:]
		newer = newer[1:]
	}
	for len(lines) > 0 && len(newer) > 0 && sameLineStorage(lines[len(lines)-1], newer[len(newer)-1]) {
		lines = lines[:len(lines)-1]
		newer = newer[:len(newer)-1]
	}
	if len(lines) == 0 {
		return bytes
	}
	if len(lines) == 1 {
		for _, line := range fullNeighbour {
			if sameLineStorage(lines[0], line) {
				return bytes
			}
		}
		return bytes + int64(len(lines[0]))
	}
	if len(fullNeighbour) == 0 {
		for _, line := range lines {
			bytes += int64(len(line))
		}
		return bytes
	}
	type span struct {
		start *byte
		size  int
	}
	shared := make(map[span]struct{}, len(fullNeighbour))
	for _, line := range fullNeighbour {
		shared[span{unsafe.StringData(line), len(line)}] = struct{}{}
	}
	for _, line := range lines {
		if _, ok := shared[span{unsafe.StringData(line), len(line)}]; !ok {
			bytes += int64(len(line))
		}
	}
	return bytes
}

// sameLineStorage detects aliasing, including when text has moved to a
// different line. Equal text alone can still occupy separate allocations.
func sameLineStorage(a, b string) bool {
	return len(a) == len(b) && (len(a) == 0 || unsafe.StringData(a) == unsafe.StringData(b))
}

// measureRestoredHistory initializes estimates on first use after loading
// a checkpoint. Persisted snapshots deliberately carry no memory metadata.
func measureRestoredHistory(stack []snapshot) {
	if len(stack) == 0 || stack[len(stack)-1].retainedBytes != 0 {
		return
	}
	var newer []string
	for i := len(stack) - 1; i >= 0; i-- {
		stack[i].retainedBytes = snapshotBytes(stack[i], newer)
		newer = stack[i].Lines
	}
}

// historyBytes totals the cached estimates of the entries still retained.
func historyBytes(stack []snapshot) int64 {
	var total int64
	for _, s := range stack {
		total += s.retainedBytes
	}
	return total
}

// trimHistory evicts from the oldest end, retaining one recovery step
// even if a single snapshot exceeds the budget by itself.
func trimHistory(stack []snapshot) []snapshot {
	total := historyBytes(stack)
	drop := 0
	for len(stack)-drop > 1 && (len(stack)-drop > maxUndoEntries || total > undoHistoryBudgetBytes) {
		total -= stack[drop].retainedBytes
		drop++
	}
	// Slicing alone would keep pointers to evicted snapshots in the stack
	// backing array, keeping their line arrays and text alive.
	clear(stack[:drop])
	return stack[drop:]
}

// appendHistory measures the new entry and discounts the text that its
// predecessor now shares with it before trimming the stack.
func appendHistory(stack []snapshot, s snapshot) []snapshot {
	measureRestoredHistory(stack)
	if len(stack) > 0 {
		last := &stack[len(stack)-1]
		last.retainedBytes = snapshotBytes(*last, s.Lines)
	}
	s.retainedBytes = snapshotBytes(s, nil)
	return trimHistory(append(stack, s))
}

// popHistory removes the newest snapshot and transfers responsibility
// for shared text to the entry it previously covered.
func popHistory(stack []snapshot) ([]snapshot, snapshot) {
	measureRestoredHistory(stack)
	last := len(stack) - 1
	s := stack[last]
	stack[last] = snapshot{}
	stack = stack[:last]
	if last > 0 {
		head := &stack[last-1]
		head.retainedBytes = snapshotBytes(*head, nil)
	}
	return trimHistory(stack), s
}

// canCoalesce reports whether a pending push of the given group should
// be skipped because it would collapse into the previous one.
func (t *Tab) canCoalesce(group undoGroup) bool {
	if t.lastUndoGroup == undoGroupNone || group == undoGroupStructural {
		return false
	}
	if t.lastUndoGroup != group {
		return false
	}
	return time.Since(t.lastUndoAt) <= undoCoalesceWindow
}

// breakUndoGroup closes the current coalescing window so the next
// content-changing op starts a fresh entry. Called from cursor-moving
// methods (the user moved the caret, so the next typing burst is
// clearly a separate intent) and from Save (a save is a natural
// "logical step" boundary).
func (t *Tab) breakUndoGroup() {
	t.lastUndoGroup = undoGroupNone
}

// CanUndo reports whether there is anything to roll back. The action
// menu uses this to enable / disable the Undo row.
func (t *Tab) CanUndo() bool {
	return len(t.undoStack) > 0
}

// CanRedo reports whether a previously undone change can be re-applied.
func (t *Tab) CanRedo() bool {
	return len(t.redoStack) > 0
}

// CanRevert reports whether the buffer differs from the original state
// captured at NewTab / Reload time. Used to gate the Revert menu row.
func (t *Tab) CanRevert() bool {
	if t.Buffer == nil {
		return false
	}
	if len(t.Buffer.Lines) != len(t.undoOriginal.Lines) {
		return true
	}
	for i, ln := range t.Buffer.Lines {
		if ln != t.undoOriginal.Lines[i] {
			return true
		}
	}
	return false
}

// Undo restores the previous snapshot. Returns true when a step was
// actually undone — false lets the caller flash a "nothing to undo"
// message. The current state is moved onto the redo stack first so a
// subsequent Redo can replay it forward.
func (t *Tab) Undo() bool {
	if len(t.undoStack) == 0 {
		return false
	}
	t.redoStack = appendHistory(t.redoStack, t.captureSnapshot())
	var prev snapshot
	t.undoStack, prev = popHistory(t.undoStack)

	t.applySnapshot(prev)
	t.Dirty = t.CanRevert()
	t.breakUndoGroup()
	return true
}

// Redo re-applies a step that was just undone. Returns true when a step
// was actually redone.
func (t *Tab) Redo() bool {
	if len(t.redoStack) == 0 {
		return false
	}
	t.undoStack = appendHistory(t.undoStack, t.captureSnapshot())
	var next snapshot
	t.redoStack, next = popHistory(t.redoStack)

	t.applySnapshot(next)
	t.Dirty = t.CanRevert()
	t.breakUndoGroup()
	return true
}

// RevertFile rewinds the buffer all the way back to the snapshot
// captured when the file was first opened (or last reloaded). The
// current state is pushed onto the undo stack first so the user can
// recover from an accidental Revert with one Undo. Returns true when
// the buffer actually changed; false if it was already at the original.
func (t *Tab) RevertFile() bool {
	if !t.CanRevert() {
		return false
	}
	t.undoStack = appendHistory(t.undoStack, t.captureSnapshot())
	t.redoStack = nil
	t.applySnapshot(t.undoOriginal)
	t.Dirty = t.CanRevert() // false now — buffer matches original
	t.breakUndoGroup()
	return true
}
