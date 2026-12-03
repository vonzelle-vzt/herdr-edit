// =============================================================================
// File: internal/editor/tab_test.go
// Author: Spicer Matthews <spicer@cloudmanic.com>
// Created: 2026-04-30
// Copyright: 2026 Cloudmanic, LLC. All rights reserved.
// =============================================================================

// Tests for the Tab type — the per-file owner of buffer + view state. We
// cover the disk I/O (NewTab, Save, Reload), the editing primitives that
// wrap Buffer (InsertString, Backspace, Delete, DeleteSelection), the
// cursor/selection movement helpers, scroll clamping, and the Render and
// HitTest methods using a tcell SimulationScreen.

package editor

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"

	"github.com/cloudmanic/spice-edit/internal/theme"
)

// newSimScreen builds a SimulationScreen of the given dimensions, ready to
// have a Tab rendered into it. The caller is responsible for Fini.
func newSimScreen(t *testing.T, w, h int) tcell.SimulationScreen {
	t.Helper()
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		t.Fatalf("scr.Init: %v", err)
	}
	scr.SetSize(w, h)
	return scr
}

// TestNewTab_ExistingFile loads a real file from disk and confirms the
// buffer matches its contents and Mtime is populated.
func TestNewTab_ExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(path, []byte("hello\nworld"), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tab, err := NewTab(path)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if tab.Buffer.String() != "hello\nworld" {
		t.Fatalf("buffer mismatch: %q", tab.Buffer.String())
	}
	if tab.Mtime.IsZero() {
		t.Fatal("expected mtime to be set")
	}
	if !tab.StyleStale {
		t.Fatal("new tab should mark styles stale")
	}
}

// TestNewTab_MissingFile creates a tab for a nonexistent path with an empty
// buffer — matches editor convention of "open" creating on first save.
func TestNewTab_MissingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ghost.txt")

	tab, err := NewTab(path)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if tab.Buffer.LineCount() != 1 || tab.Buffer.Lines[0] != "" {
		t.Fatalf("expected empty buffer, got %#v", tab.Buffer.Lines)
	}
	if !tab.Mtime.IsZero() {
		t.Fatal("missing-file tab should have zero mtime")
	}
}

// TestNewTab_EmptyPath produces a scratch tab with an empty buffer and no
// path — the "untitled" case.
func TestNewTab_EmptyPath(t *testing.T) {
	tab, err := NewTab("")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if tab.Path != "" {
		t.Fatalf("expected empty path, got %q", tab.Path)
	}
	if tab.DisplayName() != "untitled" {
		t.Fatalf("expected 'untitled', got %q", tab.DisplayName())
	}
}

// TestNewTab_UnreadableFile surfaces non-NotExist errors. We make a file
// unreadable by making its parent directory unsearchable; on Windows the
// mode bits don't behave the same way so we skip there.
func TestNewTab_UnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permissions test not portable to Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file-mode checks")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "locked")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(sub, "secret.txt")
	if err := os.WriteFile(target, []byte("nope"), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.Chmod(sub, 0000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0755) })

	if _, err := NewTab(target); err == nil {
		t.Fatal("expected error opening unreadable file")
	}
}

// TestTab_DisplayName returns the basename of Path for saved tabs.
func TestTab_DisplayName(t *testing.T) {
	tab := &Tab{Path: "/tmp/some/dir/code.go", Buffer: NewBuffer("")}
	if tab.DisplayName() != "code.go" {
		t.Fatalf("got %q", tab.DisplayName())
	}
}

// TestTab_Save_WritesAndClearsDirty round-trips a save to disk and confirms
// Dirty is cleared and Mtime refreshed.
func TestTab_Save_WritesAndClearsDirty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")

	tab, err := NewTab(path)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	tab.InsertString("payload")
	if !tab.Dirty {
		t.Fatal("expected Dirty after insert")
	}
	if err := tab.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if tab.Dirty {
		t.Fatal("Dirty should be cleared after save")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("file contents = %q", got)
	}
	if tab.Mtime.IsZero() {
		t.Fatal("expected mtime after save")
	}
}

// TestTab_Save_NoPath rejects saving an untitled tab — caller must prompt.
func TestTab_Save_NoPath(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hi")}
	if err := tab.Save(); err == nil {
		t.Fatal("expected error saving tab without a path")
	}
}

// TestTab_Save_WriteError surfaces write errors (e.g. unwritable directory).
func TestTab_Save_WriteError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission semantics differ on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file-mode checks")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })

	tab := &Tab{Path: filepath.Join(dir, "no.txt"), Buffer: NewBuffer("hi")}
	if err := tab.Save(); err == nil {
		t.Fatal("expected save error in unwritable directory")
	}
}

// TestTab_Reload_RereadsAndClampsCursor confirms that Reload picks up the
// fresh disk content and that the cursor is clamped into the new buffer.
func TestTab_Reload_RereadsAndClampsCursor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(path, []byte("aaaa\nbbbb\ncccc"), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tab, err := NewTab(path)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	// Park cursor far down; will be clamped after reload truncates.
	tab.Cursor = Position{Line: 2, Col: 4}
	tab.Anchor = Position{Line: 1, Col: 0}
	tab.Dirty = true

	if err := os.WriteFile(path, []byte("only one"), 0644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if err := tab.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if tab.Buffer.String() != "only one" {
		t.Fatalf("buffer = %q", tab.Buffer.String())
	}
	if tab.Dirty {
		t.Fatal("Dirty should be cleared")
	}
	if tab.Cursor.Line != 0 || tab.Cursor.Col > len([]rune("only one")) {
		t.Fatalf("cursor not clamped: %+v", tab.Cursor)
	}
	if tab.Anchor != tab.Cursor {
		t.Fatal("Reload should drop selection")
	}
}

// TestTab_Reload_NoPath returns an error for untitled tabs.
func TestTab_Reload_NoPath(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("")}
	if err := tab.Reload(); err == nil {
		t.Fatal("expected error reloading untitled tab")
	}
}

// TestTab_Reload_VanishedFile returns an error when the file disappears
// between opens.
func TestTab_Reload_VanishedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(path, []byte("hi"), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tab, err := NewTab(path)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := tab.Reload(); err == nil {
		t.Fatal("expected error reloading vanished file")
	}
}

// TestTab_HasSelection_AndSelectionText covers the selection accessors for
// (a) no selection, (b) anchor before cursor, (c) anchor after cursor.
func TestTab_HasSelection_AndSelectionText(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello world")}

	// (a) Empty selection.
	if tab.HasSelection() {
		t.Fatal("fresh tab should have no selection")
	}
	if tab.SelectionText() != "" {
		t.Fatal("expected empty selection text")
	}

	// (b) Anchor before cursor.
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.Cursor = Position{Line: 0, Col: 5}
	if !tab.HasSelection() {
		t.Fatal("expected selection")
	}
	if tab.SelectionText() != "hello" {
		t.Fatalf("got %q", tab.SelectionText())
	}

	// (c) Anchor after cursor — Substring returns document order.
	tab.Anchor = Position{Line: 0, Col: 11}
	tab.Cursor = Position{Line: 0, Col: 6}
	if tab.SelectionText() != "world" {
		t.Fatalf("got %q", tab.SelectionText())
	}
}

// TestTab_DeleteSelection removes the selected range and collapses both
// cursor and anchor to the start.
func TestTab_DeleteSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello world")}
	tab.Anchor = Position{Line: 0, Col: 5}
	tab.Cursor = Position{Line: 0, Col: 11}
	tab.DeleteSelection()
	if tab.Buffer.String() != "hello" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
	if tab.Cursor != tab.Anchor || tab.Cursor.Col != 5 {
		t.Fatalf("cursor not collapsed: %+v / %+v", tab.Cursor, tab.Anchor)
	}
	if !tab.Dirty || !tab.StyleStale {
		t.Fatal("expected Dirty + StyleStale set")
	}
}

// TestTab_DeleteSelection_NoSelection is a no-op when nothing is selected.
func TestTab_DeleteSelection_NoSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.DeleteSelection()
	if tab.Buffer.String() != "hello" {
		t.Fatalf("buffer changed: %q", tab.Buffer.String())
	}
	if tab.Dirty {
		t.Fatal("should not become dirty")
	}
}

// TestTab_InsertString_ReplacesSelection inserts text after first deleting
// any active selection.
func TestTab_InsertString_ReplacesSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello world")}
	tab.Anchor = Position{Line: 0, Col: 6}
	tab.Cursor = Position{Line: 0, Col: 11}
	tab.InsertString("there")
	if tab.Buffer.String() != "hello there" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
	if tab.Cursor.Col != 11 {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_InsertRune is the one-rune wrapper around InsertString.
func TestTab_InsertRune(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("ab")}
	tab.Cursor = Position{Line: 0, Col: 1}
	tab.Anchor = tab.Cursor
	tab.InsertRune('X')
	if tab.Buffer.String() != "aXb" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
}

// TestTab_InsertRune_AutoClosesBracketsAndQuotes pins the "type an opener,
// get the pair with the cursor in the middle" behaviour for every entry in
// autoClosePairs.
func TestTab_InsertRune_AutoClosesBracketsAndQuotes(t *testing.T) {
	cases := []struct {
		opener rune
		want   string
	}{
		{'(', "()"},
		{'[', "[]"},
		{'{', "{}"},
		{'"', `""`},
		{'\'', "''"},
		{'`', "``"},
	}
	for _, c := range cases {
		tab := &Tab{Buffer: NewBuffer("")}
		tab.InsertRune(c.opener)
		if tab.Buffer.Lines[0] != c.want {
			t.Fatalf("opener %q: got %q, want %q", c.opener, tab.Buffer.Lines[0], c.want)
		}
		if tab.Cursor != (Position{Line: 0, Col: 1}) {
			t.Fatalf("opener %q: cursor should sit between the pair, got %+v", c.opener, tab.Cursor)
		}
	}
}

// TestTab_InsertRune_StepsOverExistingCloser proves that typing the closer
// which is already immediately right of the cursor moves past it instead
// of inserting a duplicate — the "type through an auto-closed pair" flow.
func TestTab_InsertRune_StepsOverExistingCloser(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("()")}
	tab.Cursor = Position{Line: 0, Col: 1}
	tab.Anchor = tab.Cursor
	tab.InsertRune(')')
	if tab.Buffer.Lines[0] != "()" {
		t.Fatalf("buffer should be unchanged, got %q", tab.Buffer.Lines[0])
	}
	if tab.Cursor != (Position{Line: 0, Col: 2}) {
		t.Fatalf("cursor should step past the closer, got %+v", tab.Cursor)
	}
}

// TestTab_InsertRune_QuoteAfterWordCharDoesNotAutoClose is the apostrophe
// guard: typing `'` right after a word character (as in "don" + "'" + "t")
// must insert a single quote, not a pair — otherwise "don't" turns into
// "don”t" as the user keeps typing.
func TestTab_InsertRune_QuoteAfterWordCharDoesNotAutoClose(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("don")}
	tab.Cursor = Position{Line: 0, Col: 3}
	tab.Anchor = tab.Cursor
	tab.InsertRune('\'')
	if tab.Buffer.Lines[0] != "don'" {
		t.Fatalf("got %q, want %q", tab.Buffer.Lines[0], "don'")
	}
	tab.InsertRune('t')
	if tab.Buffer.Lines[0] != "don't" {
		t.Fatalf("got %q, want %q", tab.Buffer.Lines[0], "don't")
	}
}

// TestTab_InsertRune_QuoteAtLineStartStillAutoCloses makes sure the word-
// boundary guard doesn't over-fire: a quote at column 0 (no preceding
// character at all) should still auto-close normally.
func TestTab_InsertRune_QuoteAtLineStartStillAutoCloses(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("")}
	tab.InsertRune('"')
	if tab.Buffer.Lines[0] != `""` {
		t.Fatalf("got %q, want %q", tab.Buffer.Lines[0], `""`)
	}
}

// TestTab_InsertRune_OpenerSurroundsSelection proves that typing an opener
// with an active selection wraps the selected text in the pair instead of
// replacing it, and leaves the original text selected between the pair.
func TestTab_InsertRune_OpenerSurroundsSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("x + y")}
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.Cursor = Position{Line: 0, Col: 5}
	tab.InsertRune('(')
	if tab.Buffer.Lines[0] != "(x + y)" {
		t.Fatalf("got %q, want %q", tab.Buffer.Lines[0], "(x + y)")
	}
	if tab.Anchor != (Position{Line: 0, Col: 1}) {
		t.Fatalf("anchor should sit right after the opener, got %+v", tab.Anchor)
	}
	if tab.Cursor != (Position{Line: 0, Col: 6}) {
		t.Fatalf("cursor should sit right before the closer, got %+v", tab.Cursor)
	}
	if tab.SelectionText() != "x + y" {
		t.Fatalf("original selection should still be selected, got %q", tab.SelectionText())
	}
}

// TestTab_InsertRune_NonOpenerReplacesSelection proves surround-selection
// only kicks in for openers — typing an ordinary character with a
// selection still replaces it as before.
func TestTab_InsertRune_NonOpenerReplacesSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.Cursor = Position{Line: 0, Col: 5}
	tab.InsertRune('X')
	if tab.Buffer.Lines[0] != "X" {
		t.Fatalf("got %q, want %q", tab.Buffer.Lines[0], "X")
	}
}

// TestTab_Backspace_MidLine deletes the rune to the left of the cursor.
func TestTab_Backspace_MidLine(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.Cursor = Position{Line: 0, Col: 5}
	tab.Anchor = tab.Cursor
	tab.Backspace()
	if tab.Buffer.String() != "hell" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
	if tab.Cursor.Col != 4 {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_Backspace_StartOfBuffer is a no-op at line 0 col 0.
func TestTab_Backspace_StartOfBuffer(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hi")}
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor
	tab.Backspace()
	if tab.Buffer.String() != "hi" {
		t.Fatalf("buffer changed: %q", tab.Buffer.String())
	}
	if tab.Dirty {
		t.Fatal("should not be dirty")
	}
}

// TestTab_Backspace_JoinsLines deletes the implicit '\n' when at column 0
// of a non-first line.
func TestTab_Backspace_JoinsLines(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello\nworld")}
	tab.Cursor = Position{Line: 1, Col: 0}
	tab.Anchor = tab.Cursor
	tab.Backspace()
	if tab.Buffer.String() != "helloworld" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
	if tab.Cursor != (Position{Line: 0, Col: 5}) {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_Backspace_DeletesSelection prefers the selection over the rune.
func TestTab_Backspace_DeletesSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.Anchor = Position{Line: 0, Col: 1}
	tab.Cursor = Position{Line: 0, Col: 4}
	tab.Backspace()
	if tab.Buffer.String() != "ho" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
}

// TestTab_Backspace_DeletesEmptyPair proves the auto-close-aware
// Backspace: with the cursor sitting between a freshly auto-closed pair
// and nothing typed inside, one Backspace removes both characters instead
// of leaving a dangling closer.
func TestTab_Backspace_DeletesEmptyPair(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("")}
	tab.InsertRune('(') // buffer: "()", cursor between them
	tab.Backspace()
	if tab.Buffer.Lines[0] != "" {
		t.Fatalf("got %q, want empty buffer", tab.Buffer.Lines[0])
	}
	if tab.Cursor != (Position{Line: 0, Col: 0}) {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_Backspace_NonEmptyPairDeletesOneChar makes sure the empty-pair
// fast path doesn't over-fire: with content between the pair, Backspace
// only removes the single character to the left, same as always.
func TestTab_Backspace_NonEmptyPairDeletesOneChar(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("(x)")}
	tab.Cursor = Position{Line: 0, Col: 2}
	tab.Anchor = tab.Cursor
	tab.Backspace()
	if tab.Buffer.Lines[0] != "()" {
		t.Fatalf("got %q, want %q", tab.Buffer.Lines[0], "()")
	}
}

// TestTab_Delete_MidLine removes the rune to the right of the cursor.
func TestTab_Delete_MidLine(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor
	tab.Delete()
	if tab.Buffer.String() != "ello" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
}

// TestTab_Delete_EndOfBuffer is a no-op when the cursor is past the last
// rune of the document.
func TestTab_Delete_EndOfBuffer(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hi")}
	tab.Cursor = Position{Line: 0, Col: 2}
	tab.Anchor = tab.Cursor
	tab.Delete()
	if tab.Buffer.String() != "hi" {
		t.Fatalf("buffer changed: %q", tab.Buffer.String())
	}
}

// TestTab_Delete_JoinsLines deletes the line break at end-of-line.
func TestTab_Delete_JoinsLines(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello\nworld")}
	tab.Cursor = Position{Line: 0, Col: 5}
	tab.Anchor = tab.Cursor
	tab.Delete()
	if tab.Buffer.String() != "helloworld" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
}

// TestTab_Delete_DeletesSelection prefers the selection.
func TestTab_Delete_DeletesSelection(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.Cursor = Position{Line: 0, Col: 3}
	tab.Delete()
	if tab.Buffer.String() != "lo" {
		t.Fatalf("got %q", tab.Buffer.String())
	}
}

// TestTab_MoveCursor_Basic walks the cursor across simple line/col deltas.
func TestTab_MoveCursor_Basic(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("aaa\nbbbb\nc")}
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor

	tab.MoveCursor(0, 2, false)
	if tab.Cursor != (Position{Line: 0, Col: 2}) {
		t.Fatalf("after right: %+v", tab.Cursor)
	}
	tab.MoveCursor(1, 0, false)
	if tab.Cursor.Line != 1 {
		t.Fatalf("after down: %+v", tab.Cursor)
	}
}

// TestTab_MoveCursor_ClampsAtEdges keeps the cursor within bounds when the
// caller asks for a delta past the start or end of the buffer.
func TestTab_MoveCursor_ClampsAtEdges(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("a\nb\nc")}
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor

	tab.MoveCursor(-99, 0, false)
	if tab.Cursor.Line != 0 {
		t.Fatalf("up clamp: %+v", tab.Cursor)
	}
	tab.MoveCursor(99, 0, false)
	if tab.Cursor.Line != tab.Buffer.LineCount()-1 {
		t.Fatalf("down clamp: %+v", tab.Cursor)
	}
}

// TestTab_MoveCursor_WrapsAtLineEdges wraps to neighbouring lines when col
// goes below zero or past end.
func TestTab_MoveCursor_WrapsAtLineEdges(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("ab\ncd")}

	// Past end of line 0 wraps to start of line 1.
	tab.Cursor = Position{Line: 0, Col: 2}
	tab.Anchor = tab.Cursor
	tab.MoveCursor(0, 1, false)
	if tab.Cursor != (Position{Line: 1, Col: 0}) {
		t.Fatalf("forward wrap: %+v", tab.Cursor)
	}

	// Before start of line 1 wraps to end of line 0.
	tab.Cursor = Position{Line: 1, Col: 0}
	tab.Anchor = tab.Cursor
	tab.MoveCursor(0, -1, false)
	if tab.Cursor != (Position{Line: 0, Col: 2}) {
		t.Fatalf("backward wrap: %+v", tab.Cursor)
	}

	// At document start, going left clamps to col 0.
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor
	tab.MoveCursor(0, -1, false)
	if tab.Cursor != (Position{Line: 0, Col: 0}) {
		t.Fatalf("left at start: %+v", tab.Cursor)
	}

	// At document end, going right clamps at end of last line.
	tab.Cursor = Position{Line: 1, Col: 2}
	tab.Anchor = tab.Cursor
	tab.MoveCursor(0, 1, false)
	if tab.Cursor != (Position{Line: 1, Col: 2}) {
		t.Fatalf("right at end: %+v", tab.Cursor)
	}
}

// TestTab_MoveCursor_Extend leaves Anchor in place when extend=true.
func TestTab_MoveCursor_Extend(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("abcdef")}
	tab.Cursor = Position{Line: 0, Col: 1}
	tab.Anchor = tab.Cursor
	tab.MoveCursor(0, 3, true)
	if tab.Anchor != (Position{Line: 0, Col: 1}) {
		t.Fatalf("anchor moved: %+v", tab.Anchor)
	}
	if tab.Cursor != (Position{Line: 0, Col: 4}) {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_MoveCursor_DownAdjustsCol clamps Col when the new line is shorter.
func TestTab_MoveCursor_DownAdjustsCol(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("longer line\nshort")}
	tab.Cursor = Position{Line: 0, Col: 11}
	tab.Anchor = tab.Cursor
	tab.MoveCursor(1, 0, false)
	if tab.Cursor.Line != 1 || tab.Cursor.Col != 5 {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_MoveCursorTo clamps the target into the buffer.
func TestTab_MoveCursorTo(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("abc\nde")}
	tab.MoveCursorTo(Position{Line: 99, Col: 99}, false)
	if tab.Cursor != (Position{Line: 1, Col: 2}) {
		t.Fatalf("not clamped: %+v", tab.Cursor)
	}
	if tab.Anchor != tab.Cursor {
		t.Fatal("expected anchor moved with cursor")
	}

	// extend=true keeps anchor.
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.MoveCursorTo(Position{Line: 0, Col: 2}, true)
	if tab.Anchor != (Position{Line: 0, Col: 0}) {
		t.Fatalf("anchor moved: %+v", tab.Anchor)
	}
}

// TestTab_MoveLineHome_End covers both home and end movement.
func TestTab_MoveLineHome_End(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello")}
	tab.Cursor = Position{Line: 0, Col: 3}
	tab.Anchor = tab.Cursor

	tab.MoveLineHome(false)
	if tab.Cursor.Col != 0 {
		t.Fatalf("home: %+v", tab.Cursor)
	}
	tab.MoveLineEnd(false)
	if tab.Cursor.Col != 5 {
		t.Fatalf("end: %+v", tab.Cursor)
	}

	// extend=true preserves anchor.
	tab.Anchor = Position{Line: 0, Col: 2}
	tab.Cursor = Position{Line: 0, Col: 4}
	tab.MoveLineHome(true)
	if tab.Anchor != (Position{Line: 0, Col: 2}) {
		t.Fatal("anchor moved on extend home")
	}
	tab.MoveLineEnd(true)
	if tab.Anchor != (Position{Line: 0, Col: 2}) {
		t.Fatal("anchor moved on extend end")
	}
}

// TestTab_SelectAll spans the whole buffer.
func TestTab_SelectAll(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("foo\nbar")}
	tab.SelectAll()
	if tab.Anchor != (Position{Line: 0, Col: 0}) {
		t.Fatalf("anchor wrong: %+v", tab.Anchor)
	}
	if tab.Cursor != (Position{Line: 1, Col: 3}) {
		t.Fatalf("cursor wrong: %+v", tab.Cursor)
	}
}

// TestTab_EnsureVisible_Scrolls walks the cursor off-screen in each
// direction and confirms ScrollY/ScrollX move to bring it back.
func TestTab_EnsureVisible_Scrolls(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer(strings.Repeat("xxxxxxxxxxxxxxxxxxxx\n", 50))}

	// Cursor below viewport.
	tab.Cursor = Position{Line: 30, Col: 0}
	tab.EnsureVisible(40, 10)
	if tab.ScrollY != 30-10+1 {
		t.Fatalf("ScrollY = %d", tab.ScrollY)
	}

	// Cursor above viewport.
	tab.ScrollY = 20
	tab.Cursor = Position{Line: 5, Col: 0}
	tab.EnsureVisible(40, 10)
	if tab.ScrollY != 5 {
		t.Fatalf("ScrollY = %d", tab.ScrollY)
	}

	// Cursor right of viewport.
	tab.ScrollX = 0
	tab.Cursor = Position{Line: 5, Col: 18}
	tab.EnsureVisible(20, 10) // contentW = 20-6-1 = 13
	if tab.ScrollX == 0 {
		t.Fatalf("expected ScrollX > 0, got %d", tab.ScrollX)
	}

	// Tiny viewport — contentW clamped to 1.
	tab.EnsureVisible(1, 1)
	if tab.ScrollX < 0 || tab.ScrollY < 0 {
		t.Fatalf("negative scroll: %d %d", tab.ScrollX, tab.ScrollY)
	}
}

// TestTab_Scroll_NeverNegative bounds ScrollY at 0 even with a negative
// delta from cell zero.
func TestTab_Scroll_NeverNegative(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("a\nb\nc")}
	tab.Scroll(-10)
	if tab.ScrollY != 0 {
		t.Fatalf("ScrollY = %d", tab.ScrollY)
	}
	tab.Scroll(2)
	if tab.ScrollY != 2 {
		t.Fatalf("ScrollY = %d", tab.ScrollY)
	}
}

// TestTab_Render_DrawsLineNumbersAndContent renders into a SimulationScreen
// and reads cells back to confirm the gutter and the first line of content
// are visible. We don't pin colors — only the characters.
func TestTab_Render_DrawsLineNumbersAndContent(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()

	tab, err := NewTab("")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	tab.Buffer = NewBuffer("hello\nworld")
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor

	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	scr.Show()

	cells, w, _ := scr.GetContents()
	if w != 40 {
		t.Fatalf("width = %d", w)
	}
	// Reconstruct the first row.
	var row0 strings.Builder
	for i := 0; i < w; i++ {
		c := cells[i]
		if len(c.Runes) > 0 {
			row0.WriteRune(c.Runes[0])
		} else {
			row0.WriteRune(' ')
		}
	}
	got := row0.String()
	if !strings.Contains(got, "1") {
		t.Errorf("expected line number 1 in row 0, got %q", got)
	}
	if !strings.Contains(got, "hello") {
		t.Errorf("expected 'hello' in row 0, got %q", got)
	}

	// Cursor should be visible somewhere in the rendered area.
	cx, cy, vis := scr.GetCursor()
	if !vis {
		t.Fatal("cursor not visible")
	}
	if cy != 0 {
		t.Errorf("cursor row = %d, want 0", cy)
	}
	if cx < defaultGutterWidth {
		t.Errorf("cursor col %d should be past the gutter", cx)
	}
}

// TestTab_Render_HighlightsSelection draws a selection and confirms Render
// completes cleanly with mid-line cursor visibility — selection bg is theme
// dependent so we just ensure no panic and the cursor lands at col 5.
func TestTab_Render_HighlightsSelection(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("hello world")
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.Cursor = Position{Line: 0, Col: 5}

	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	cx, _, vis := scr.GetCursor()
	if !vis {
		t.Fatal("cursor hidden")
	}
	wantCx := defaultGutterWidth + 1 + 5
	if cx != wantCx {
		t.Errorf("cursor x = %d, want %d", cx, wantCx)
	}
}

// TestTab_Render_HidesCursorWhenOffscreen confirms the cursor is hidden
// when scroll has pushed the cursor's line out of view (cursorMoved=false
// so EnsureVisible doesn't drag it back).
func TestTab_Render_HidesCursorWhenOffscreen(t *testing.T) {
	scr := newSimScreen(t, 40, 5)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(strings.Repeat("x\n", 50))
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor
	tab.cursorMoved = false
	tab.ScrollY = 20 // far past line 0

	tab.Render(scr, theme.Default(), 0, 0, 40, 5)
	if _, _, vis := scr.GetCursor(); vis {
		t.Fatal("expected cursor to be hidden")
	}
}

// TestTab_HitTest_ContentClick converts a click on a content cell back to
// the matching buffer Position.
func TestTab_HitTest_ContentClick(t *testing.T) {
	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("hello\nworld")

	pos, ok := tab.HitTest(defaultGutterWidth+1+2, 1, 40, 10)
	if !ok {
		t.Fatal("expected ok")
	}
	if pos != (Position{Line: 1, Col: 2}) {
		t.Fatalf("pos wrong: %+v", pos)
	}
}

// TestTab_HitTest_GutterClick treats clicks in the gutter as col 0 of that
// line — convenient for click-to-select-line.
func TestTab_HitTest_GutterClick(t *testing.T) {
	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("hello\nworld")

	pos, ok := tab.HitTest(0, 1, 40, 10)
	if !ok {
		t.Fatal("expected ok")
	}
	if pos != (Position{Line: 1, Col: 0}) {
		t.Fatalf("pos wrong: %+v", pos)
	}
}

// TestTab_HitTest_OutOfBounds returns ok=false when the click is below the
// last line or above the area.
func TestTab_HitTest_OutOfBounds(t *testing.T) {
	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("hi")

	if _, ok := tab.HitTest(10, -1, 40, 10); ok {
		t.Fatal("expected !ok for negative y")
	}
	if _, ok := tab.HitTest(10, 99, 40, 10); ok {
		t.Fatal("expected !ok for huge y")
	}
	// Click on a row that is past the buffer's last line (still within h).
	tab.ScrollY = 0
	if _, ok := tab.HitTest(10, 5, 40, 10); ok {
		t.Fatal("expected !ok past last line")
	}
}

// TestTab_HitTest_ClampsColumnAtLineEnd never returns a Col past the line's
// rune length.
func TestTab_HitTest_ClampsColumnAtLineEnd(t *testing.T) {
	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("ab")

	pos, ok := tab.HitTest(defaultGutterWidth+1+50, 0, 80, 10)
	if !ok {
		t.Fatal("expected ok")
	}
	if pos.Col != 2 {
		t.Fatalf("col = %d, want 2", pos.Col)
	}
}

// TestTab_Render_ExpandsTabsToTabStops confirms that a real \t in the
// buffer paints across multiple cells until the next 4-cell tab stop.
// Without this, the cell directly after a tab character would read as
// ' ' (not 'a'), and indented lines wouldn't line up with each other.
func TestTab_Render_ExpandsTabsToTabStops(t *testing.T) {
	scr := newSimScreen(t, 40, 5)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("\tabc")
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor

	tab.Render(scr, theme.Default(), 0, 0, 40, 5)
	scr.Show()

	cells, w, _ := scr.GetContents()
	cellRune := func(col int) rune {
		c := cells[col]
		if len(c.Runes) == 0 {
			return ' '
		}
		return c.Runes[0]
	}
	// Content starts at col defaultGutterWidth+1. The tab fills 4 cells, so
	// 'a' lands at content+4, 'b' at +5, 'c' at +6.
	contentCol := defaultGutterWidth + 1
	if w < contentCol+7 {
		t.Fatalf("simulated screen too narrow: w=%d", w)
	}
	if got := cellRune(contentCol + 4); got != 'a' {
		t.Errorf("expected 'a' at content+4, got %q", got)
	}
	if got := cellRune(contentCol + 5); got != 'b' {
		t.Errorf("expected 'b' at content+5, got %q", got)
	}
	if got := cellRune(contentCol + 6); got != 'c' {
		t.Errorf("expected 'c' at content+6, got %q", got)
	}
}

// TestTab_HitTest_InsideTabSnapsToTab proves a click anywhere inside a
// tab's 4-cell visual span returns the tab's rune column. Without this,
// clicks would silently land on phantom positions where there's nothing
// to edit.
func TestTab_HitTest_InsideTabSnapsToTab(t *testing.T) {
	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("\tx")

	contentX := defaultGutterWidth + 1
	for offset := 0; offset < 4; offset++ {
		pos, ok := tab.HitTest(contentX+offset, 0, 40, 10)
		if !ok {
			t.Fatalf("HitTest offset %d returned !ok", offset)
		}
		if pos.Col != 0 {
			t.Errorf("offset %d: col = %d, want 0 (the tab)", offset, pos.Col)
		}
	}
	// Cell 4 is the first cell of 'x' — should land on rune 1.
	pos, _ := tab.HitTest(contentX+4, 0, 40, 10)
	if pos.Col != 1 {
		t.Errorf("cell after tab: col = %d, want 1", pos.Col)
	}
}

// TestTab_NewTab_DetectsIndent ties the editor.Tab type to the
// indent-detection step so opening a tab-indented file makes Tab key
// inserts use a real tab. Pinned at this layer so a future refactor
// can't accidentally drop the call without a test failing.
func TestTab_NewTab_DetectsIndent(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "x.go")
	if err := os.WriteFile(target, []byte("package x\n\nfunc x() {\n\treturn 1\n}\n"), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tab, err := NewTab(target)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if tab.IndentUnit != "\t" {
		t.Fatalf("expected tab IndentUnit, got %q", tab.IndentUnit)
	}
}

// TestTab_clampScroll_BoundsScroll exercises clampScroll via Render: when
// ScrollY is set absurdly high, clampScroll caps it so the file stays
// visible.
func TestTab_clampScroll_BoundsScroll(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(strings.Repeat("x\n", 5))
	tab.ScrollY = 9999
	tab.cursorMoved = false

	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	if tab.ScrollY > tab.Buffer.LineCount() {
		t.Fatalf("ScrollY not clamped: %d", tab.ScrollY)
	}
}

// TestTab_ScrollH_AdjustsAndClamps confirms that ScrollH adds the delta
// and never lets ScrollX go negative — mirroring how Scroll behaves for
// the vertical axis.
func TestTab_ScrollH_AdjustsAndClamps(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("hello world")}
	tab.ScrollH(5)
	if tab.ScrollX != 5 {
		t.Fatalf("ScrollX = %d, want 5", tab.ScrollX)
	}
	tab.ScrollH(-100)
	if tab.ScrollX != 0 {
		t.Fatalf("ScrollX after negative delta = %d, want 0", tab.ScrollX)
	}
}

// TestTab_Render_OverflowIndicator_Right paints a long line into a narrow
// viewport and confirms a '›' glyph appears at the rightmost content cell,
// signaling that more content exists off-screen. Without this affordance
// the user has no way to discover horizontal scroll is available.
func TestTab_Render_OverflowIndicator_Right(t *testing.T) {
	scr := newSimScreen(t, 20, 5)
	defer scr.Fini()

	tab, _ := NewTab("")
	// 30 chars on one line; viewport content width = 20 - defaultGutterWidth - 1 = 13.
	tab.Buffer = NewBuffer(strings.Repeat("x", 30))
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor

	tab.Render(scr, theme.Default(), 0, 0, 20, 5)
	scr.Show()

	cells, w, _ := scr.GetContents()
	// Last cell of row 0 should be the right-overflow glyph.
	last := cells[w-1]
	if len(last.Runes) == 0 || last.Runes[0] != '›' {
		t.Fatalf("expected '›' at row 0 col %d, got %q", w-1, string(last.Runes))
	}
}

// TestTab_Render_OverflowIndicator_Left scrolls a long line right and
// confirms a '‹' glyph appears at the leftmost content cell to signal
// off-screen content to the left.
func TestTab_Render_OverflowIndicator_Left(t *testing.T) {
	scr := newSimScreen(t, 20, 5)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(strings.Repeat("x", 30))
	tab.ScrollX = 10
	tab.Cursor = Position{Line: 0, Col: 10}
	tab.Anchor = tab.Cursor

	tab.Render(scr, theme.Default(), 0, 0, 20, 5)
	scr.Show()

	cells, w, _ := scr.GetContents()
	// First content cell is at column defaultGutterWidth + 1.
	left := cells[defaultGutterWidth+1]
	if len(left.Runes) == 0 || left.Runes[0] != '‹' {
		t.Fatalf("expected '‹' at row 0 col %d, got %q", defaultGutterWidth+1, string(left.Runes))
	}
	_ = w
}

// TestTab_Render_NoOverflowIndicator_WhenLineFits is the negative control:
// a line that fits within contentW should NOT get a '›' glyph painted over
// its trailing real content.
func TestTab_Render_NoOverflowIndicator_WhenLineFits(t *testing.T) {
	scr := newSimScreen(t, 40, 5)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("short")
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.Anchor = tab.Cursor

	tab.Render(scr, theme.Default(), 0, 0, 40, 5)
	scr.Show()

	cells, w, _ := scr.GetContents()
	for i := 0; i < w; i++ {
		if len(cells[i].Runes) > 0 && (cells[i].Runes[0] == '›' || cells[i].Runes[0] == '‹') {
			t.Fatalf("unexpected overflow glyph at col %d", i)
		}
	}
}

// TestGutterWidthFor pins the dynamic gutter width: files up to 9999 lines
// keep the default six-cell gutter, and each extra digit grows it by one so
// the git change-bar always has a blank leading cell to sit in.
func TestGutterWidthFor(t *testing.T) {
	cases := []struct {
		lines int
		want  int
	}{
		{0, 6}, {1, 6}, {999, 6}, {9999, 6},
		{10000, 7}, {99999, 7}, {100000, 8},
	}
	for _, c := range cases {
		if got := gutterWidthFor(c.lines); got != c.want {
			t.Errorf("gutterWidthFor(%d) = %d, want %d", c.lines, got, c.want)
		}
	}
}

// TestTab_RenderSkipsHighlightWhenNotStale confirms Render only re-tokenises
// the visible rows when something actually changed. Without this gate every
// redraw, including mouse moves, would re-tokenise for nothing, and the
// StyleStale flag set by every edit would be written but never read. We
// count tokenisations (hlRuns) rather than comparing the outer slice, since
// the slice is deliberately reused across recomputes now.
func TestTab_RenderSkipsHighlightWhenNotStale(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("package main\nfunc main() {}\n")
	tab.StyleStale = true

	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	if tab.Styles == nil {
		t.Fatal("expected first render to highlight")
	}
	runs := tab.hlRuns
	if runs != 1 {
		t.Fatalf("first render should tokenise once, got %d", runs)
	}

	// Second render with no content, scroll, or height change: should reuse
	// the existing styles grid instead of re-tokenising.
	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	if tab.hlRuns != runs {
		t.Fatal("expected Render to skip re-highlight when nothing changed")
	}

	// An edit marks styles stale, so the next render must recompute.
	tab.StyleStale = true
	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	if tab.hlRuns != runs+1 {
		t.Fatal("expected Render to re-highlight after StyleStale set")
	}
}

// TestTab_RenderRecomputesHighlightOnScroll confirms a scroll refills the
// style grid for the new viewport even though the content is unchanged. The
// grid is indexed by absolute line number and carries only the visible rows,
// so the new rows must be populated and the old ones dropped. A short scroll
// inside the lexed lead window is served from it without tokenising again;
// a jump past the lead margin in a big file must tokenise afresh.
func TestTab_RenderRecomputesHighlightOnScroll(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(strings.Repeat("package main\n", 2000))
	tab.StyleStale = true

	tab.Render(scr, theme.Default(), 0, 0, 40, 10) // ScrollY clamps to 0
	if tab.Styles == nil || tab.Styles[0] == nil {
		t.Fatal("expected first render to highlight row 0")
	}
	runs := tab.hlRuns

	// Short scroll, cursorMoved=false so EnsureVisible doesn't snap back.
	tab.ScrollY = 20
	tab.cursorMoved = false
	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	if tab.hlRuns != runs {
		t.Fatalf("scroll inside the lead window should reuse the lexed grid, tokenised %d more time(s)", tab.hlRuns-runs)
	}
	if tab.Styles[0] != nil {
		t.Fatal("row 0 left the viewport and should have been dropped from Styles")
	}
	if tab.Styles[20] == nil || tab.Styles[29] == nil {
		t.Fatal("rows of the new viewport must be populated after a scroll")
	}

	// A big jump leaves the window and must re-tokenise.
	tab.ScrollY = 1000
	tab.cursorMoved = false
	tab.Render(scr, theme.Default(), 0, 0, 40, 10)
	if tab.hlRuns != runs+1 {
		t.Fatalf("scroll past the lead window should tokenise once more, got %d", tab.hlRuns-runs)
	}
	if tab.Styles[1000] == nil || tab.Styles[20] != nil {
		t.Fatal("Styles should carry exactly the new viewport after a long scroll")
	}
}

// TestTab_ScrollReuseNeverShowsStaleColours is the safety net for the scroll
// shortcut: after an edit the reused lead grid must not be consulted, or the
// edited line would keep the colours of the text it replaced. Line 0 starts
// as a Go comment (SynComment, italic); typing over it must re-colour it
// even though the scroll position is unchanged and inside the lead window.
func TestTab_ScrollReuseNeverShowsStaleColours(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()
	th := theme.Default()

	tab, _ := NewTab("")
	tab.Path = "x.go"
	tab.Buffer = NewBuffer("// note\n" + strings.Repeat("var a = 1\n", 100))
	tab.StyleStale = true
	tab.Render(scr, th, 0, 0, 40, 10)

	commentFG, _, _ := tab.Styles[0][0].Decompose()
	if commentFG != th.SynComment {
		t.Fatalf("setup: line 0 should start as a comment, fg=%v", commentFG)
	}

	// Scroll away and back inside the lead window: reuse, no tokenising.
	runs := tab.hlRuns
	tab.ScrollY = 5
	tab.cursorMoved = false
	tab.Render(scr, th, 0, 0, 40, 10)
	tab.ScrollY = 0
	tab.Render(scr, th, 0, 0, 40, 10)
	if tab.hlRuns != runs {
		t.Fatalf("setup: scrolling inside the window should reuse, tokenised %d times", tab.hlRuns-runs)
	}

	// Edit line 0 so it is no longer a comment, then render at the same scroll.
	tab.Buffer.Lines[0] = "var z = 2"
	tab.StyleStale = true
	tab.Render(scr, th, 0, 0, 40, 10)
	if tab.hlRuns != runs+1 {
		t.Fatalf("an edit must force a re-tokenise, runs went %d -> %d", runs, tab.hlRuns)
	}
	fg, _, _ := tab.Styles[0][0].Decompose()
	if fg == th.SynComment {
		t.Fatal("line 0 kept its stale comment colour after the edit")
	}

	// A change in line count with StyleStale lost must still not reuse.
	tab.Buffer.Lines = append(tab.Buffer.Lines, "var q = 3")
	tab.ScrollY = 3
	tab.cursorMoved = false
	runs = tab.hlRuns
	tab.Render(scr, th, 0, 0, 40, 10)
	if tab.hlRuns != runs+1 {
		t.Fatal("a changed line count must invalidate the retained lead grid")
	}
	if len(tab.Styles) != len(tab.Buffer.Lines) {
		t.Fatalf("Styles must be re-sized to the buffer: %d vs %d", len(tab.Styles), len(tab.Buffer.Lines))
	}
}

// TestTab_LexerCacheInvalidatesOnKeyChange pins the lexer cache's contract:
// it is reused while HighlightKey is unchanged, and a rename (new key) both
// drops it and re-colours the buffer even though StyleStale was never set.
// Go's `func` is a keyword; in plain text it is not, so the colour differs.
func TestTab_LexerCacheInvalidatesOnKeyChange(t *testing.T) {
	scr := newSimScreen(t, 40, 10)
	defer scr.Fini()
	th := theme.Default()

	tab, _ := NewTab("")
	tab.Path = "a.go"
	tab.Buffer = NewBuffer("func main() {}")
	tab.StyleStale = true
	tab.Render(scr, th, 0, 0, 40, 10)

	if tab.hlLexer == nil || tab.hlLexerKey != "a.go" {
		t.Fatalf("lexer should be cached under a.go, got key %q", tab.hlLexerKey)
	}
	cached := tab.hlLexer
	if got := tab.lexerFor("a.go", "ignored"); got != cached {
		t.Fatal("same key must return the cached lexer")
	}
	fg, _, _ := tab.Styles[0][0].Decompose()
	if fg != th.SynKeyword {
		t.Fatalf("setup: `func` should be a keyword in a.go, fg=%v", fg)
	}

	// Rename to plain text with no edit: key change alone must re-highlight.
	tab.Path = "a.txt"
	tab.cursorMoved = false
	tab.Render(scr, th, 0, 0, 40, 10)
	if tab.hlLexerKey != "a.txt" {
		t.Fatalf("cache should now be keyed a.txt, got %q", tab.hlLexerKey)
	}
	fg, _, _ = tab.Styles[0][0].Decompose()
	if fg == th.SynKeyword {
		t.Fatal("renamed to .txt but `func` is still coloured as a Go keyword")
	}

	// A content-sniffed (unmatched) key is never cached.
	tab.Path = ""
	tab.StyleStale = true
	tab.Render(scr, th, 0, 0, 40, 10)
	if tab.hlLexer != nil || tab.hlLexerKey != "" {
		t.Fatal("a lexer chosen by content sniffing must not be cached")
	}
}

// BenchmarkHighlightScroll measures the steady-state cost of scrolling one
// line at a time through a 20k-line Go file. Almost every step stays inside
// the lexed lead window and so should cost a re-slice, not a tokenise; the
// periodic re-centre is included so the number is honest.
func BenchmarkHighlightScroll(b *testing.B) {
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		b.Fatal(err)
	}
	defer scr.Fini()
	scr.SetSize(120, 40)

	tab, _ := NewTab("")
	tab.Path = "big.go"
	tab.Buffer = NewBuffer(strings.Repeat("func f() { return 1 } // comment\n", 20000))
	th := theme.Default()
	tab.Render(scr, th, 0, 0, 120, 40)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tab.ScrollY = 5000 + i%4000
		tab.cursorMoved = false
		tab.Render(scr, th, 0, 0, 120, 40)
	}
	b.ReportMetric(float64(tab.hlRuns)/float64(b.N), "lex/op")
}

// TestTab_Render_GitMarkerDoesNotOverlapLineNumber is the regression test for
// the change-bar covering a line-number digit on files past 10000 lines.
// Before the dynamic gutter, "10000" rendered as "▌0000" with the bar
// overwriting the first digit. The gutter now grows by one cell per extra
// digit so the marker always sits in a blank leading cell.
func TestTab_Render_GitMarkerDoesNotOverlapLineNumber(t *testing.T) {
	const w = 60
	scr := newSimScreen(t, w, 10)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(strings.Repeat("x\n", 9999) + "x") // exactly 10000 lines
	tab.GitLines = map[int]GitLineChange{9999: GitLineModified}
	tab.ScrollY = 9990 // line 9999 (display 10000) lands on the last visible row
	tab.cursorMoved = false

	tab.Render(scr, theme.Default(), 0, 0, w, 10)
	scr.Show()

	cells, _, _ := scr.GetContents()
	const row = 9 // last visible row -> line 9999
	cellRune := func(col int) rune {
		c := cells[row*w+col]
		if len(c.Runes) == 0 {
			return ' '
		}
		return c.Runes[0]
	}
	if got := cellRune(0); got != '▌' {
		t.Errorf("expected git marker at col 0, got %q", got)
	}
	want := "10000"
	for i, r := range want {
		if got := cellRune(1 + i); got != r {
			t.Errorf("col %d: got %q, want %q", 1+i, got, string(r))
		}
	}
}

// TestBreakpointGutterDrawsOverGitBar is oracle #1 from the Lane B stage 1
// brief: when a line carries BOTH a git change-bar and a breakpoint mark, the
// gutter cell must show the breakpoint glyph, not the git bar. Reads the
// actual rendered cell via GetContents rather than recomputing the expected
// glyph from the same priority logic under test — a self-referential oracle
// already let a one-column overlay bug ship in this repo once.
func TestBreakpointGutterDrawsOverGitBar(t *testing.T) {
	const w = 40
	scr := newSimScreen(t, w, 10)
	defer scr.Fini()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(strings.Repeat("x\n", 9) + "x")
	tab.GitLines = map[int]GitLineChange{3: GitLineModified}
	tab.SetMark(3, Mark{Kind: MarkBreakpoint, Enabled: true})
	tab.cursorMoved = false

	tab.Render(scr, theme.Default(), 0, 0, w, 10)
	scr.Show()

	cells, _, _ := scr.GetContents()
	const row = 3
	c := cells[row*w+0]
	if len(c.Runes) == 0 || c.Runes[0] != '●' {
		got := ' '
		if len(c.Runes) > 0 {
			got = c.Runes[0]
		}
		t.Fatalf("gutter col 0 on a line with both a git marker and a breakpoint = %q, want the breakpoint glyph '●'", got)
	}
}

// TestAllBufferMutationsGoThroughMarkWrappers reads the mutating source files'
// OWN text and fails if a raw t.Buffer.InsertString( / t.Buffer.DeleteRange(
// call appears outside the bodies of bufInsert / bufDelete. Those two
// functions are the only place lines actually move, and therefore the only
// place marks get renumbered — a call site that bypasses them would leave a
// breakpoint silently pointing at the wrong line, with nothing else able to
// catch it, because Marks itself would look perfectly fine right up until the
// next edit above it drifted it off course. Opinionated, but it's the
// machine-checkable form of the invariant, which this repo's own culture
// prefers over pinning the symptom instead (see CLAUDE.md's LSP-caller
// grep).
//
// 🔴 The file list is the point. This test hardcoded "tab.go", so find.go
// mutated the buffer raw for its whole life — Tab.ReplaceAll drifted every
// mark below every replacement and no test could see it — and a raw mutation
// in conflict.go would have been invisible the same way. A SECOND copy of this
// test per file is not the fix: two copies of a rule that must agree is
// exactly the drift gutterMarker's own doc comment warns about, and this one
// would be invisible when they disagreed. Add new mutating files here.
func TestAllBufferMutationsGoThroughMarkWrappers(t *testing.T) {
	files := []string{"tab.go", "find.go", "conflict.go"}
	funcStart := regexp.MustCompile(`^func \(t \*Tab\) (\w+)\(`)
	rawCall := regexp.MustCompile(`t\.Buffer\.(InsertString|DeleteRange)\(`)
	allowed := map[string]bool{"bufInsert": true, "bufDelete": true}

	for _, name := range files {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		current := ""
		for i, line := range strings.Split(string(src), "\n") {
			if m := funcStart.FindStringSubmatch(line); m != nil {
				current = m[1]
			} else if line == "}" {
				current = ""
			}
			if rawCall.MatchString(line) && !allowed[current] {
				t.Errorf("%s:%d: raw buffer mutation %q outside bufInsert/bufDelete (in func %q) — route it through the mark-tracking wrapper",
					name, i+1, strings.TrimSpace(line), current)
			}
		}
	}
}

// TestRustDoesNotAutoCloseALifetimeApostrophe is the bug this per-language
// work exists to fix. In Rust `'a` is a LIFETIME, not the start of a string,
// so upstream's language configuration deliberately omits `'` from Rust's
// auto-closing pairs. The old package-level table closed it for every file
// type, so writing `fn longest<'a>` produced `fn longest<”a>` and the user
// had to delete a quote on every generic bound. Go and Python do pair it, and
// must keep doing so — a fix that switched the apostrophe off everywhere would
// pass a test that only looked at Rust.
func TestRustDoesNotAutoCloseALifetimeApostrophe(t *testing.T) {
	rust := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("")}
	rust.InsertRune('\'')
	if rust.Buffer.Lines[0] != "'" {
		t.Errorf("rust: typing ' gave %q, want %q (a lifetime must not be paired)", rust.Buffer.Lines[0], "'")
	}
	if rust.Cursor != (Position{Line: 0, Col: 1}) {
		t.Errorf("rust: cursor should sit after the lone quote, got %+v", rust.Cursor)
	}

	// The real-world shape: a lifetime inside a generic bound.
	bound := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("fn longest<")}
	bound.Cursor = Position{Line: 0, Col: 11}
	bound.Anchor = bound.Cursor
	bound.InsertRune('\'')
	bound.InsertRune('a')
	if bound.Buffer.Lines[0] != "fn longest<'a" {
		t.Errorf("rust: got %q, want %q", bound.Buffer.Lines[0], "fn longest<'a")
	}

	// Rust still pairs everything it should.
	for _, c := range []struct{ open, want rune }{{'(', ')'}, {'[', ']'}, {'{', '}'}, {'"', '"'}} {
		tab := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("")}
		tab.InsertRune(c.open)
		if got, want := tab.Buffer.Lines[0], string(c.open)+string(c.want); got != want {
			t.Errorf("rust: opener %q gave %q, want %q", c.open, got, want)
		}
	}

	// The same keystroke in Go and Python still pairs.
	for _, path := range []string{"main.go", "main.py"} {
		tab := &Tab{Path: path, Buffer: NewBuffer("")}
		tab.InsertRune('\'')
		if tab.Buffer.Lines[0] != "''" {
			t.Errorf("%s: typing ' gave %q, want %q", path, tab.Buffer.Lines[0], "''")
		}
		if tab.Cursor != (Position{Line: 0, Col: 1}) {
			t.Errorf("%s: cursor should sit between the pair, got %+v", path, tab.Cursor)
		}
	}
}

// TestUnknownLanguageFallsBackToTheGlobalPairs is the no-regression guard for
// every file type the table does not cover. `.wat` is one such: it is
// contributed by a VS Code extension that lives in a different repository, so
// it is deliberately outside the data we took. Those files must keep the six
// pairs the editor has always had, not lose auto-close entirely — which is
// exactly what a language-aware rewrite with no fallback would do.
func TestUnknownLanguageFallsBackToTheGlobalPairs(t *testing.T) {
	for _, path := range []string{"module.wat", "notes.xyzzy", "", "scratch"} {
		for open, want := range autoClosePairs {
			tab := &Tab{Path: path, Buffer: NewBuffer("")}
			tab.InsertRune(open)
			if got, expect := tab.Buffer.Lines[0], string(open)+string(want); got != expect {
				t.Errorf("%q: opener %q gave %q, want %q — the fallback was lost", path, open, got, expect)
			}
		}
		// Step-over and empty-pair backspace ride on the same table.
		tab := &Tab{Path: path, Buffer: NewBuffer("")}
		tab.InsertRune('(')
		tab.InsertRune(')')
		if tab.Buffer.Lines[0] != "()" || tab.Cursor.Col != 2 {
			t.Errorf("%q: step-over broken, got %q at %+v", path, tab.Buffer.Lines[0], tab.Cursor)
		}
		tab.Cursor = Position{Line: 0, Col: 1}
		tab.Anchor = tab.Cursor
		tab.Backspace()
		if tab.Buffer.Lines[0] != "" {
			t.Errorf("%q: empty-pair backspace broken, got %q", path, tab.Buffer.Lines[0])
		}
	}
}

// TestAutoCloseStepOverAndBackspaceFollowTheLanguage proves the language table
// reaches all three auto-close behaviours, not just the insert. Rust does not
// pair `'`, so a `'` sitting right of the cursor must NOT be stepped over
// (that would swallow the keystroke and leave the user unable to type a second
// lifetime), and Backspace between two of them must delete one character
// rather than treating them as an auto-inserted pair.
func TestAutoCloseStepOverAndBackspaceFollowTheLanguage(t *testing.T) {
	step := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("x'")}
	step.Cursor = Position{Line: 0, Col: 1}
	step.Anchor = step.Cursor
	step.InsertRune('\'')
	if step.Buffer.Lines[0] != "x''" {
		t.Errorf("rust: ' must be inserted, not stepped over; got %q", step.Buffer.Lines[0])
	}

	back := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("''")}
	back.Cursor = Position{Line: 0, Col: 1}
	back.Anchor = back.Cursor
	back.Backspace()
	if back.Buffer.Lines[0] != "'" {
		t.Errorf("rust: backspace between two quotes should delete one, got %q", back.Buffer.Lines[0])
	}

	// Go treats the same three keystrokes as a pair, because Go's config does.
	goStep := &Tab{Path: "main.go", Buffer: NewBuffer("x'")}
	goStep.Cursor = Position{Line: 0, Col: 1}
	goStep.Anchor = goStep.Cursor
	goStep.InsertRune('\'')
	if goStep.Buffer.Lines[0] != "x'" || goStep.Cursor.Col != 2 {
		t.Errorf("go: ' should step over the existing one, got %q at %+v", goStep.Buffer.Lines[0], goStep.Cursor)
	}
	goBack := &Tab{Path: "main.go", Buffer: NewBuffer("''")}
	goBack.Cursor = Position{Line: 0, Col: 1}
	goBack.Anchor = goBack.Cursor
	goBack.Backspace()
	if goBack.Buffer.Lines[0] != "" {
		t.Errorf("go: backspace should remove the empty pair, got %q", goBack.Buffer.Lines[0])
	}
}

// TestSurroundSelectionFollowsTheLanguage pins the surrounding pairs as a
// table distinct from the auto-closing one. Rust surrounds a selection with
// `<`/`>` — useful for generics — while never auto-closing a typed `<`, which
// would pair every less-than in the file. Reusing one map for both would have
// to give up one of those behaviours.
func TestSurroundSelectionFollowsTheLanguage(t *testing.T) {
	tab := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("T")}
	tab.Anchor = Position{Line: 0, Col: 0}
	tab.Cursor = Position{Line: 0, Col: 1}
	tab.InsertRune('<')
	if tab.Buffer.Lines[0] != "<T>" {
		t.Errorf("rust: selection surround with < gave %q, want %q", tab.Buffer.Lines[0], "<T>")
	}
	if tab.SelectionText() != "T" {
		t.Errorf("rust: original selection should survive, got %q", tab.SelectionText())
	}

	// A typed `<` with no selection must stay an ordinary character.
	plain := &Tab{Path: "src/lib.rs", Buffer: NewBuffer("a ")}
	plain.Cursor = Position{Line: 0, Col: 2}
	plain.Anchor = plain.Cursor
	plain.InsertRune('<')
	if plain.Buffer.Lines[0] != "a <" {
		t.Errorf("rust: a typed < must not auto-close, got %q", plain.Buffer.Lines[0])
	}

	// Go has no angle-bracket surround, so `<` replaces the selection there.
	goTab := &Tab{Path: "main.go", Buffer: NewBuffer("T")}
	goTab.Anchor = Position{Line: 0, Col: 0}
	goTab.Cursor = Position{Line: 0, Col: 1}
	goTab.InsertRune('<')
	if goTab.Buffer.Lines[0] != "<" {
		t.Errorf("go: < should replace the selection, got %q", goTab.Buffer.Lines[0])
	}
}

// manyLinesBuffer returns n lines of ordinary prose, each containing many
// "e" runes, for benchmarks that need a big file with a huge match list.
func manyLinesBuffer(n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = "the quick brown fox jumps over the lazy dog // line"
	}
	return strings.Join(lines, "\n")
}

// findHighlightText reads a rendered SimulationScreen and returns the text
// that sits under the "other match" background and under the "current
// match" background, each in row-major (reading) order. It looks only at
// what was actually painted, so a highlight landing one cell off shows up as
// the wrong text rather than being hidden by a copy of the layout formula.
func findHighlightText(scr tcell.SimulationScreen, w, h int, th theme.Theme) (others, current string) {
	cells, _, _ := scr.GetContents()
	var o, c strings.Builder
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			cell := cells[y*w+x]
			_, bg, _ := cell.Style.Decompose()
			switch bg {
			case th.FindMatch:
				o.WriteRune(cell.Runes[0])
			case th.FindCurrent:
				c.WriteRune(cell.Runes[0])
			}
		}
	}
	return o.String(), c.String()
}

// TestTab_Render_FindMatchStylingLandsOnMatchedCells renders the unwrapped
// path with a case-insensitive query and asserts, from the painted cells,
// that exactly the matched text is tinted, the focused match gets the loud
// colour and the rest the soft one.
func TestTab_Render_FindMatchStylingLandsOnMatchedCells(t *testing.T) {
	w, h := 40, 8
	scr := newSimScreen(t, w, h)
	defer scr.Fini()
	th := theme.Default()

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer("Foo bar foo\nxx FOO yy\nnothing here\nlast foo")
	tab.SetFindQuery("foo")
	if len(tab.FindMatches) != 4 {
		t.Fatalf("setup: want 4 matches, got %d", len(tab.FindMatches))
	}
	tab.FindIndex = 1 // the lowercase "foo" on line 0

	tab.Render(scr, th, 0, 0, w, h)
	scr.Show()

	others, current := findHighlightText(scr, w, h, th)
	if current != "foo" {
		t.Fatalf("current-match cells spell %q, want %q", current, "foo")
	}
	if others != "FooFOOfoo" {
		t.Fatalf("other-match cells spell %q, want %q (matched text only, in reading order)", others, "FooFOOfoo")
	}
}

// BenchmarkRenderWithManyFindMatches renders one frame of a 20k-line
// buffer while the find bar holds the query "e" (tens of thousands of
// matches). It is the regression guard for matchAtRune: the old linear
// scan made each painted cell cost O(matches), so a frame took seconds.
func BenchmarkRenderWithManyFindMatches(b *testing.B) {
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		b.Fatal(err)
	}
	defer scr.Fini()
	scr.SetSize(120, 40)

	tab, _ := NewTab("")
	tab.Buffer = NewBuffer(manyLinesBuffer(20000))
	tab.SetFindQuery("e")
	tab.ScrollY = 10000
	tab.FindIndex = 0
	th := theme.Default()
	tab.Render(scr, th, 0, 0, 120, 40)
	b.ReportMetric(float64(len(tab.FindMatches)), "matches")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tab.Render(scr, th, 0, 0, 120, 40)
	}
}

// benchmarkLongLineSizes keeps render and highlighting fixtures comparable.
var benchmarkLongLineSizes = []struct {
	name string
	size int
}{
	{"10KiB", 10 << 10},
	{"1MiB", 1 << 20},
	{"5MiB", 5 << 20},
}

// benchmarkLongLineTab builds one JS line with dense tokens and no whitespace.
func benchmarkLongLineTab(size int) *Tab {
	const statement = "a.push(b[c+1]||d(e.f));"
	const prefix = "const a=[];"
	body := size - len(prefix)
	line := prefix + strings.Repeat(statement, body/len(statement)) + strings.Repeat(";", body%len(statement))
	tab, _ := NewTab("")
	tab.Path = "bundle.min.js"
	tab.Buffer = NewBuffer(line)
	return tab
}

// benchmarkLongLineRender isolates steady-state repaint with syntax styles warm.
func benchmarkLongLineRender(b *testing.B, wrap bool) {
	for _, size := range benchmarkLongLineSizes {
		b.Run(size.name, func(b *testing.B) {
			scr := tcell.NewSimulationScreen("UTF-8")
			if err := scr.Init(); err != nil {
				b.Fatal(err)
			}
			b.Cleanup(scr.Fini)
			scr.SetSize(120, 40)

			tab := benchmarkLongLineTab(size.size)
			tab.Wrap = wrap
			th := theme.Default()
			tab.refreshStyles(40, th)
			b.ReportAllocs()
			for b.Loop() {
				tab.Render(scr, th, 0, 0, 120, 40)
			}
		})
	}
}

// BenchmarkRenderLongLine measures repainting an unwrapped minified file during redraws.
func BenchmarkRenderLongLine(b *testing.B) {
	benchmarkLongLineRender(b, false)
}

// benchmarkLargeEditTab places the cursor in the middle of a 50,000-line file.
func benchmarkLargeEditTab(path string) *Tab {
	const line = "value := compute(input)"
	tab, _ := NewTab("")
	tab.Path = path
	tab.Buffer = NewBuffer(strings.Repeat(line+"\n", 49_999) + line)
	tab.Cursor = Position{Line: 25_000, Col: 5}
	tab.Anchor = tab.Cursor
	tab.initUndo()
	return tab
}

// BenchmarkEditLargeBuffer measures one independent keystroke and its undo
// capture in a large file. Undo between samples restores identical input.
func BenchmarkEditLargeBuffer(b *testing.B) {
	for _, edit := range []struct {
		name  string
		apply func(*Tab)
	}{
		{"InsertRune", func(tab *Tab) { tab.InsertRune('x') }},
		{"Backspace", (*Tab).Backspace},
		{"Enter", func(tab *Tab) { tab.InsertString("\n") }},
	} {
		b.Run(edit.name, func(b *testing.B) {
			tab := benchmarkLargeEditTab("large.go")
			b.ReportAllocs()
			for b.Loop() {
				edit.apply(tab)
				b.StopTimer()
				if !tab.Undo() {
					b.Fatal("edit failed to produce an undo snapshot")
				}
				b.StartTimer()
			}
		})
	}
}

// BenchmarkSaveLargeBuffer measures saving the file and checkpointing a deep undo history.
func BenchmarkSaveLargeBuffer(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	tab := benchmarkLargeEditTab(filepath.Join(dir, "large.go"))
	for range 50 {
		tab.InsertString("x")
	}
	if len(tab.undoStack) != 50 {
		b.Fatalf("got %d undo snapshots, want 50", len(tab.undoStack))
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := tab.Save(); err != nil {
			b.Fatal(err)
		}
	}
	undoDir, err := persistUndoDir()
	if err != nil {
		b.Fatal(err)
	}
	if _, err := os.Stat(persistUndoFile(undoDir, tab.Path)); err != nil {
		b.Fatalf("save did not persist undo history: %v", err)
	}
}

// TestUnwrappedRenderScrolledGrid pins glyphs and styles when ScrollX starts inside a tab.
func TestUnwrappedRenderScrolledGrid(t *testing.T) {
	const w, h = 16, 5
	tab := wrapTab("é\tAB\tCDEFGHIJKLMNOP"+strings.Repeat("z", 4096), "", "!", "abc\tXYZ")
	tab.Wrap = false
	tab.ScrollX = 2
	tab.Cursor = Position{Line: 0, Col: 6}
	tab.Anchor = Position{Line: 0, Col: 15}
	tab.FindMatches = []Match{{Line: 0, Col: 3, Width: 2}, {Line: 0, Col: 8, Width: 3}}
	tab.FindIndex = 1
	th := theme.Default()
	base := tcell.StyleDefault.Background(th.BG).Foreground(th.Text)
	active := base.Background(th.LineHL)
	styles := map[tcell.Style]byte{
		base: '.', active: 'c', base.Foreground(th.Muted): 'g',
		active.Foreground(th.AccentSoft): 'n', active.Foreground(th.Muted): 'o',
		active.Background(th.Selection): 's', active.Background(th.FindMatch): 'm',
		active.Background(th.FindCurrent).Foreground(th.BG): 'f',
	}
	scr := newSimScreen(t, w, h)
	defer scr.Fini()
	tab.Render(scr, th, 0, 0, w, h)
	want := []struct{ glyphs, styles string }{
		{"    1  ‹ AB  CD›", "nnnnnccoccmmmcso"},
		{"    2  ‹        ", "ggggg..g........"},
		{"    3  ‹        ", "ggggg..g........"},
		{"    4  ‹ XYZ    ", "ggggg..g........"},
		{"                ", "................"},
	}
	for y := range h {
		var glyphs, codes strings.Builder
		for x := range w {
			r, _, style, _ := scr.GetContent(x, y)
			glyphs.WriteRune(r)
			code, ok := styles[style]
			if !ok {
				t.Fatalf("unexpected style at (%d,%d): %v", x, y, style)
			}
			codes.WriteByte(code)
		}
		if glyphs.String() != want[y].glyphs || codes.String() != want[y].styles {
			t.Errorf("row %d = %q %q; want %q %q", y, glyphs.String(), codes.String(), want[y].glyphs, want[y].styles)
		}
	}
	x, y, visible := scr.GetCursor()
	if x != 14 || y != 0 || !visible {
		t.Errorf("cursor = (%d,%d), visible %t; want (14,0), visible", x, y, visible)
	}
	x, y, visible = tab.ScreenPos(0, 6, w, h)
	if x != 14 || y != 0 || !visible {
		t.Errorf("overlay = (%d,%d), visible %t; want (14,0), visible", x, y, visible)
	}
}
