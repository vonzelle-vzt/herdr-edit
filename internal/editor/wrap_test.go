// =============================================================================
// File: internal/editor/wrap_test.go
// Author: Vonzelle Brown
// Created: 2026-07-30
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package editor

import (
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"

	"github.com/cloudmanic/spice-edit/internal/theme"
)

// wrapTab builds a tab with the given lines and wrapping on.
func wrapTab(lines ...string) *Tab {
	t := &Tab{Wrap: true}
	t.Buffer = &Buffer{Lines: lines}
	return t
}

// TestLineSegmentsBreaksOnWords is the difference between word wrap and chopping at the edge.
func TestLineSegmentsBreaksOnWords(t *testing.T) {
	tab := wrapTab("the quick brown fox jumps")
	segs := tab.lineSegments(0, 10)
	if len(segs) < 2 {
		t.Fatalf("expected several rows, got %d", len(segs))
	}
	runes := tab.Buffer.LineRunes(0)
	for i, s := range segs {
		text := string(runes[s.Start:s.End])
		if len([]rune(text)) > 10 {
			t.Fatalf("segment %d is %d runes, over the 10-column width: %q", i, len([]rune(text)), text)
		}
		// No row may begin mid-word, i.e. every break landed after a space.
		if i > 0 && s.Start > 0 && runes[s.Start-1] != ' ' {
			t.Fatalf("segment %d starts mid-word at %q", i, text)
		}
	}
}

// TestLineSegmentsHardBreaksLongTokens covers the case with no break point available: a minified line
// or a base64 blob must still be shown, cut hard, rather than looping or vanishing.
func TestLineSegmentsHardBreaksLongTokens(t *testing.T) {
	long := strings.Repeat("x", 95)
	tab := wrapTab(long)
	segs := tab.lineSegments(0, 10)
	if len(segs) != 10 {
		t.Fatalf("95 chars at width 10 should be 10 rows, got %d", len(segs))
	}
	// Every rune must be covered exactly once, in order — no gaps, no repeats.
	next := 0
	for _, s := range segs {
		if s.Start != next {
			t.Fatalf("segment starts at %d, expected %d (gap or overlap)", s.Start, next)
		}
		if s.End <= s.Start {
			t.Fatal("empty segment would loop forever")
		}
		next = s.End
	}
	if next != 95 {
		t.Fatalf("segments covered %d runes, want 95", next)
	}
}

// TestLineSegmentsEmptyLine — an empty line still occupies a row and the cursor can sit on it.
func TestLineSegmentsEmptyLine(t *testing.T) {
	tab := wrapTab("")
	if got := tab.wrapRowsFor(0, 20); got != 1 {
		t.Fatalf("empty line should occupy 1 row, got %d", got)
	}
}

// TestWrapColumnRoundTrip is the assertion that matters most: a cursor column must survive the trip
// to a screen position and back. If this drifts, clicks land on the wrong character — the worst class
// of editor bug and the reason wrapping is gated behind its own path.
func TestWrapColumnRoundTrip(t *testing.T) {
	lines := []string{
		"the quick brown fox jumps over the lazy dog",
		strings.Repeat("z", 40),
		"short",
		"a世界b x😀y\tz",
		"",
		"tabs\tand\tmore\ttabs\there\tto\tcheck\tstops",
	}
	tab := wrapTab(lines...)
	for _, contentW := range []int{8, 13, 20, 37} {
		for line := range lines {
			runes := tab.Buffer.LineRunes(line)
			for col := 0; col <= len(runes); col++ {
				seg, off := tab.segmentOfCol(line, col, contentW)
				back := tab.colAtSegmentVisual(line, seg, off, contentW)
				if back != col {
					t.Fatalf("w=%d line=%d col=%d -> seg %d off %d -> col %d",
						contentW, line, col, seg, off, back)
				}
			}
		}
	}
}

// TestWrapRowAtWalksRowsInOrder pins the row->line mapping the renderer and the click router share.
func TestWrapRowAtWalksRowsInOrder(t *testing.T) {
	tab := wrapTab(strings.Repeat("a", 25), "b", strings.Repeat("c", 12))
	contentW := 10
	// 25/10 = 3 rows, then 1, then 2 = 6 rows total.
	want := []struct{ line, seg int }{
		{0, 0}, {0, 1}, {0, 2}, {1, 0}, {2, 0}, {2, 1},
	}
	for row, exp := range want {
		line, seg, ok := tab.wrapRowAt(row, contentW)
		if !ok {
			t.Fatalf("row %d: not ok", row)
		}
		if line != exp.line || seg != exp.seg {
			t.Fatalf("row %d -> line %d seg %d, want line %d seg %d", row, line, seg, exp.line, exp.seg)
		}
	}
	if _, _, ok := tab.wrapRowAt(len(want), contentW); ok {
		t.Fatal("a row past the end of the document must report not-ok")
	}
}

// TestWrapEnsureVisibleReachesDeepIntoALongLine is why ScrollSub exists. A single line longer than the
// viewport was unscrollable without it: you saw the first screenful and could not reach the rest.
func TestWrapEnsureVisibleReachesDeepIntoALongLine(t *testing.T) {
	tab := wrapTab(strings.Repeat("q", 500))
	contentW, viewH := 10, 5 // 50 rows of content in a 5-row window

	tab.Cursor = Position{Line: 0, Col: 480}
	tab.wrapEnsureVisible(contentW, viewH)

	rows := tab.wrapVisualRows(tab.ScrollY, tab.ScrollSub, 0, 480, contentW)
	if rows < 0 || rows >= viewH {
		t.Fatalf("cursor is %d rows from the top of a %d-row viewport", rows, viewH)
	}
	if tab.ScrollSub == 0 {
		t.Fatal("expected a sub-row scroll offset for a cursor deep inside one line")
	}

	// And back to the start.
	tab.Cursor = Position{Line: 0, Col: 0}
	tab.wrapEnsureVisible(contentW, viewH)
	if tab.ScrollY != 0 || tab.ScrollSub != 0 {
		t.Fatalf("cursor at 0:0 should reset the top, got line %d sub %d", tab.ScrollY, tab.ScrollSub)
	}
}

// TestWrapEnsureVisibleClearsScrollX — a stale horizontal offset from unwrapped mode would shift every
// wrapped row sideways.
func TestWrapEnsureVisibleClearsScrollX(t *testing.T) {
	tab := wrapTab("hello world")
	tab.ScrollX = 7
	tab.wrapEnsureVisible(20, 10)
	if tab.ScrollX != 0 {
		t.Fatalf("ScrollX should be cleared when wrapping, got %d", tab.ScrollX)
	}
}

// TestWrapScrollMovesByScreenRows — a wheel notch should travel the same visual distance whether the
// lines under it wrap or not.
func TestWrapScrollMovesByScreenRows(t *testing.T) {
	tab := wrapTab(strings.Repeat("a", 30), "b", "c")
	contentW := 10 // line 0 is 3 rows

	tab.wrapScroll(2, contentW)
	if tab.ScrollY != 0 || tab.ScrollSub != 2 {
		t.Fatalf("two rows down should stay inside line 0 at sub 2, got line %d sub %d",
			tab.ScrollY, tab.ScrollSub)
	}
	tab.wrapScroll(1, contentW)
	if tab.ScrollY != 1 || tab.ScrollSub != 0 {
		t.Fatalf("the next row should be line 1, got line %d sub %d", tab.ScrollY, tab.ScrollSub)
	}
	tab.wrapScroll(-1, contentW)
	if tab.ScrollY != 0 || tab.ScrollSub != 2 {
		t.Fatalf("scrolling back should re-enter line 0 at its last row, got line %d sub %d",
			tab.ScrollY, tab.ScrollSub)
	}
	// Cannot scroll above the document.
	tab.wrapScroll(-99, contentW)
	if tab.ScrollY != 0 || tab.ScrollSub != 0 {
		t.Fatalf("clamped at the top, got line %d sub %d", tab.ScrollY, tab.ScrollSub)
	}
}

// TestWrapNeverLoops guards the shape of bug that hangs an editor rather than misdrawing it: a
// segmenter that can emit a zero-width row never terminates.
func TestWrapNeverLoops(t *testing.T) {
	for _, contentW := range []int{1, 2, 3} {
		tab := wrapTab("ab cd ef", strings.Repeat("x", 20), "\t\t\t", "a世界😀b")
		for line := 0; line < tab.Buffer.LineCount(); line++ {
			segs := tab.lineSegments(line, contentW)
			if len(segs) == 0 {
				t.Fatalf("w=%d line=%d: no segments", contentW, line)
			}
			for _, s := range segs {
				if s.End <= s.Start {
					t.Fatalf("w=%d line=%d: non-progressing segment %+v", contentW, line, s)
				}
			}
			if line == 3 && contentW == 2 && len(segs) != 5 {
				t.Fatalf("two-cell rows should keep each rune of a世界😀b on its own row: %+v", segs)
			}
		}
	}
}

// TestRenderWrappedPaintsContinuationRows is the end-to-end check: a long line must actually appear on
// more than one row, with no content lost off the right edge and no '›' overflow marker, because
// nothing is off-screen any more.
func TestRenderWrappedPaintsContinuationRows(t *testing.T) {
	text := "alpha bravo charlie delta echo foxtrot golf hotel india"
	tab := wrapTab(text)
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		t.Fatal(err)
	}
	defer scr.Fini()
	w, h := 30, 10
	scr.SetSize(w, h)

	tab.Render(scr, theme.Default(), 0, 0, w, h)
	scr.Show()

	rows := screenRows(scr, w, h)
	if strings.Contains(strings.Join(rows, "\n"), "›") {
		t.Fatalf("wrapped output must not show the horizontal-overflow marker:\n%s", strings.Join(rows, "\n"))
	}

	// Every word must be present somewhere on screen — that is the user-visible promise.
	flat := strings.Join(rows, " ")
	for _, word := range strings.Fields(text) {
		if !strings.Contains(flat, word) {
			t.Fatalf("word %q was lost:\n%s", word, strings.Join(rows, "\n"))
		}
	}

	// It has to occupy more than one row, or nothing wrapped.
	used := 0
	for _, r := range rows {
		if strings.TrimSpace(r) != "" {
			used++
		}
	}
	if used < 2 {
		t.Fatalf("expected continuation rows, only %d row(s) had content:\n%s", used, strings.Join(rows, "\n"))
	}

	// The line number appears once; continuation rows carry the ↪ marker instead.
	if n := strings.Count(flat, "↪"); n != used-1 {
		t.Fatalf("expected %d continuation markers, got %d:\n%s", used-1, n, strings.Join(rows, "\n"))
	}
}

// TestRenderWrappedFindMatchStylingLandsOnMatchedCells is the Wrap=true twin
// of the unwrapped find-styling test. The line is narrow enough to wrap, so
// matches land on continuation rows; the painted cells under the match
// colours must still spell exactly the matched text, current match loud.
func TestRenderWrappedFindMatchStylingLandsOnMatchedCells(t *testing.T) {
	w, h := 16, 12
	scr := newSimScreen(t, w, h)
	defer scr.Fini()
	th := theme.Default()

	tab := wrapTab("alpha foo beta Foo gamma foo delta", "FOO at the end")
	tab.SetFindQuery("foo")
	if len(tab.FindMatches) != 4 {
		t.Fatalf("setup: want 4 matches, got %d", len(tab.FindMatches))
	}
	tab.FindIndex = 2 // the lowercase "foo" after gamma

	tab.Render(scr, th, 0, 0, w, h)
	scr.Show()

	rows := screenRows(scr, w, h)
	if !strings.Contains(strings.Join(rows, "\n"), "↪") {
		t.Fatalf("setup: expected the long line to wrap:\n%s", strings.Join(rows, "\n"))
	}
	others, current := findHighlightText(scr, w, h, th)
	if current != "foo" {
		t.Fatalf("current-match cells spell %q, want %q\n%s", current, "foo", strings.Join(rows, "\n"))
	}
	if others != "fooFooFOO" {
		t.Fatalf("other-match cells spell %q, want %q\n%s", others, "fooFooFOO", strings.Join(rows, "\n"))
	}
}

// TestRenderUnwrappedStillClips is the regression guard for the mode that already worked: with Wrap
// off, the original geometry must be untouched, overflow marker and all.
func TestRenderUnwrappedStillClips(t *testing.T) {
	tab := wrapTab(strings.Repeat("word ", 40))
	tab.Wrap = false
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		t.Fatal(err)
	}
	defer scr.Fini()
	w, h := 30, 10
	scr.SetSize(w, h)

	tab.Render(scr, theme.Default(), 0, 0, w, h)
	scr.Show()
	flat := strings.Join(screenRows(scr, w, h), "\n")
	if !strings.Contains(flat, "›") {
		t.Fatalf("unwrapped mode must still show the overflow marker:\n%s", flat)
	}
	if strings.Contains(flat, "↪") {
		t.Fatalf("unwrapped mode must not draw continuation markers:\n%s", flat)
	}
}

// screenRows reads the simulation screen back as strings.
func screenRows(scr tcell.SimulationScreen, w, h int) []string {
	cells, cw, _ := scr.GetContents()
	out := make([]string, 0, h)
	for y := 0; y < h; y++ {
		var b strings.Builder
		for x := 0; x < w; x++ {
			r := cells[y*cw+x].Runes
			if len(r) == 0 {
				b.WriteByte(' ')
				continue
			}
			b.WriteRune(r[0])
		}
		out = append(out, b.String())
	}
	return out
}

// TestBreakpointGutterDrawsWhenWrapped is oracle #2 from the Lane B stage 1
// brief, and the whole reason renderWrapped exists as a documented risk: the
// unwrapped Render path and this one duplicate the gutter-priority decision
// in two different innermost loops, so a fix applied to only one leaves
// breakpoints invisible in every wrapped tab with no error anywhere. Same
// assertion shape as TestBreakpointGutterDrawsOverGitBar (tab_test.go), just
// driven through renderWrapped instead of Render.
//
// Confirmed RED against an implementation that patched only tab.go's Render
// and left this file's gutter block untouched — see the Lane B stage 1
// report for the captured failure output.
func TestBreakpointGutterDrawsWhenWrapped(t *testing.T) {
	const w = 40
	scr := newSimScreen(t, w, 10)
	defer scr.Fini()

	tab := wrapTab("x", "x", "x", "x")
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
		t.Fatalf("wrapped gutter col 0 on the marked line = %q, want the breakpoint glyph '●'", got)
	}
}

// BenchmarkRenderWrappedLongLine measures soft-wrap repaint cost for minified files.
func BenchmarkRenderWrappedLongLine(b *testing.B) {
	benchmarkLongLineRender(b, true)
}

// TestWrappedFrameAfterEdit checks that changes to row breaks reach the next frame.
func TestWrappedFrameAfterEdit(t *testing.T) {
	tab := wrapTab(strings.Repeat("abcd", 4096))
	th := theme.Default()
	const contentW = 8
	x := gutterWidthFor(1) + 1
	scr := newSimScreen(t, x+contentW, 4)
	defer scr.Fini()
	tab.Render(scr, th, 0, 0, x+contentW, 4)
	before, _, _, _ := scr.GetContent(x, 1)
	if before != 'a' {
		t.Fatalf("second row began with %q; want a", before)
	}
	tab.InsertRune('Z')
	tab.Render(scr, th, 0, 0, x+contentW, 4)
	first, _, _, _ := scr.GetContent(x, 0)
	second, _, _, _ := scr.GetContent(x, 1)
	if first != 'Z' || second != 'd' {
		t.Fatalf("row starts after edit = %q, %q; want Z, d", first, second)
	}
}

// TestWrapSegmentsReuse checks reuse and invalidation when the width changes.
func TestWrapSegmentsReuse(t *testing.T) {
	tab := wrapTab("abcdabcd")
	first := tab.lineSegments(0, 4)
	if again := tab.lineSegments(0, 4); &again[0] != &first[0] {
		t.Fatal("same line and width recomputed segments")
	}
	if wider := tab.lineSegments(0, 8); len(wider) != 1 || wider[0].End != 8 {
		t.Fatalf("wider layout reused old breaks: %v", wider)
	}
}
