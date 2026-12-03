// =============================================================================
// File: internal/app/diagnostics_test.go
// Author: Vonzelle Brown
// Created: 2026-07-29
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"

	"github.com/cloudmanic/spice-edit/internal/lsp"
)

// diag is a small constructor so the tests read as behaviour rather than as
// struct literals.
func diag(line, startCol, endCol int, sev lsp.Severity, msg string) lsp.Diagnostic {
	return lsp.Diagnostic{
		Range: lsp.Range{
			Start: lsp.Position{Line: line, Character: startCol},
			End:   lsp.Position{Line: line, Character: endCol},
		},
		Severity: sev,
		Message:  msg,
	}
}

// appWithFile builds an app with one file open, ready to receive diagnostics.
func appWithFile(t testing.TB, content string) (*App, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t, root)
	a.openFile(path)
	return a, path
}

// TestDiagnosticsReplaceRatherThanAccumulate pins the most important semantic in
// the protocol: a server publishes the COMPLETE list for a document every time,
// including an empty list once everything is fixed. Merging would leave repaired
// problems underlined forever.
func TestDiagnosticsReplaceRatherThanAccumulate(t *testing.T) {
	a, path := appWithFile(t, "package main\n\nfunc main() {}\n")
	uri := lsp.URI(path)

	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: uri,
		diags: []lsp.Diagnostic{diag(0, 0, 4, lsp.SeverityError, "first")}})
	if got := len(a.diagnosticsFor(path)); got != 1 {
		t.Fatalf("expected 1 diagnostic, got %d", got)
	}

	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: uri,
		diags: []lsp.Diagnostic{diag(1, 0, 4, lsp.SeverityWarning, "second")}})
	got := a.diagnosticsFor(path)
	if len(got) != 1 || got[0].Message != "second" {
		t.Fatalf("publish must replace, got %+v", got)
	}

	// The empty publish is how a server says "all clear".
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: uri, diags: nil})
	if got := a.diagnosticsFor(path); len(got) != 0 {
		t.Fatalf("an empty publish must clear the file, got %+v", got)
	}
}

// TestDiagnosticsIgnoreUnknownURI guards against a percent-encoding mismatch
// quietly attaching problems to a path nothing will ever look up.
func TestDiagnosticsIgnoreUnknownURI(t *testing.T) {
	a, _ := appWithFile(t, "package main\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: "not-a-uri",
		diags: []lsp.Diagnostic{diag(0, 0, 1, lsp.SeverityError, "x")}})
	if len(a.diagnostics) != 0 {
		t.Fatalf("unparseable URI should be dropped, got %+v", a.diagnostics)
	}
}

// TestDiagnosticAtPrefersSeverity covers the status line: with a hint and an
// error on the same word, the error is what the user needs to read.
func TestDiagnosticAtPrefersSeverity(t *testing.T) {
	a, path := appWithFile(t, "package main\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path), diags: []lsp.Diagnostic{
		diag(0, 0, 7, lsp.SeverityHint, "hint here"),
		diag(0, 0, 7, lsp.SeverityError, "real problem"),
	}})
	d := a.diagnosticAt(path, 0, 3)
	if d == nil || d.Message != "real problem" {
		t.Fatalf("expected the error to win, got %+v", d)
	}
	if d := a.diagnosticAt(path, 5, 0); d != nil {
		t.Fatalf("no diagnostic on that line, got %+v", d)
	}
}

// TestCoversHandlesZeroWidthRanges matters because servers really do emit them
// for "something is missing here", and an exclusive-End reading alone would
// match nothing at all.
func TestCoversHandlesZeroWidthRanges(t *testing.T) {
	zero := lsp.Diagnostic{Range: lsp.Range{
		Start: lsp.Position{Line: 3, Character: 8},
		End:   lsp.Position{Line: 3, Character: 8},
	}}
	if !covers(zero, 3, 8) {
		t.Error("a zero-width range must still match the cell it points at")
	}
	if covers(zero, 3, 9) {
		t.Error("zero-width range matched the wrong cell")
	}

	span := diag(2, 4, 9, lsp.SeverityError, "x")
	if !covers(span, 2, 4) || !covers(span, 2, 8) {
		t.Error("start and last-inside column must match")
	}
	if covers(span, 2, 9) {
		t.Error("End is exclusive")
	}
	if covers(span, 2, 3) {
		t.Error("before the start must not match")
	}
}

// TestDiagnosticStatusSummarises checks the fallback the status bar shows when
// the cursor is not sitting on a problem.
func TestDiagnosticStatusSummarises(t *testing.T) {
	a, path := appWithFile(t, "package main\n\nfunc main() {}\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path), diags: []lsp.Diagnostic{
		diag(2, 0, 4, lsp.SeverityError, "boom"),
		diag(2, 6, 9, lsp.SeverityError, "bang"),
		diag(1, 0, 1, lsp.SeverityWarning, "meh"),
	}})

	tab := a.activeTabPtr()
	tab.Cursor.Line, tab.Cursor.Col = 0, 0 // not on any diagnostic
	if got := a.diagnosticStatus(); got != "2 errors, 1 warning" {
		t.Errorf("summary = %q", got)
	}

	tab.Cursor.Line, tab.Cursor.Col = 2, 1 // now on one
	if got := a.diagnosticStatus(); !strings.Contains(got, "boom") || !strings.HasPrefix(got, "error:") {
		t.Errorf("specific = %q", got)
	}
}

// TestDiagnosticStatusIncludesCode surfaces things like TS2304, which is what a
// user actually searches for.
func TestDiagnosticStatusIncludesCode(t *testing.T) {
	a, path := appWithFile(t, "package main\n")
	d := diag(0, 0, 7, lsp.SeverityError, "Cannot find name")
	d.Code = json.RawMessage(`2304`)
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{d}})
	a.activeTabPtr().Cursor.Line, a.activeTabPtr().Cursor.Col = 0, 1
	if got := a.diagnosticStatus(); !strings.Contains(got, "[2304]") {
		t.Errorf("status should carry the code, got %q", got)
	}
}

// TestOverlayUnderlinesTheRightCells is the one that proves a squiggle lands
// where the server said. It reads the rendered screen rather than trusting the
// arithmetic, because the whole class of bug here is off-by-a-gutter.
func TestOverlayUnderlinesTheRightCells(t *testing.T) {
	a, path := appWithFile(t, "package main\n\nfunc oops() {}\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{diag(2, 5, 9, lsp.SeverityError, "undefined: oops")}})

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(120, 40)
	a.width, a.height = 120, 40
	a.draw()
	scr.Show()

	tab := a.activeTabPtr()
	ex, ey, _, _ := a.editorRect()
	gut := tab.GutterWidth() + 1 // contentStart — see ScreenPos's doc comment
	cells, w, _ := scr.GetContents()

	underlined := func(col int) bool {
		x := ex + gut + col
		y := ey + 2 // buffer line 2, no scroll
		_, _, attr := cells[y*w+x].Style.Decompose()
		return attr&tcell.AttrUnderline != 0
	}
	for col := 5; col < 9; col++ {
		if !underlined(col) {
			t.Errorf("column %d should be underlined", col)
		}
	}
	if underlined(4) || underlined(9) {
		t.Error("underline leaked outside the reported range")
	}
}

// TestOverlaySkipsScrolledOffLines guards the coordinate guard: without it a
// diagnostic above the viewport would be drawn over the tab bar.
func TestOverlaySkipsScrolledOffLines(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString("line of code here\n")
	}
	a, path := appWithFile(t, b.String())
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{diag(0, 0, 4, lsp.SeverityError, "way up top")}})

	tab := a.activeTabPtr()
	tab.ScrollY = 150 // the diagnostic is now far above the viewport

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(120, 40)
	a.width, a.height = 120, 40
	a.draw() // must not panic or paint outside the editor rect
	scr.Show()

	// The tab bar (row 0) must be untouched by the overlay.
	cells, w, _ := scr.GetContents()
	for x := 0; x < w; x++ {
		if _, _, attr := cells[0*w+x].Style.Decompose(); attr&tcell.AttrUnderline != 0 {
			t.Fatalf("overlay painted onto the tab bar at x=%d", x)
		}
	}
}

// screenText reads the row at y from a simulation screen's contents as a
// plain string, so overlay tests can assert on substrings instead of poking
// individual cells.
func screenText(cells []tcell.SimCell, w, y int) string {
	var b strings.Builder
	for x := 0; x < w; x++ {
		b.WriteRune(cells[y*w+x].Runes[0])
	}
	return b.String()
}

// TestInlineMessageRendersAfterLine is the core Error Lens assertion: the
// diagnostic's own message shows up dimmed past the end of the offending
// line, in addition to the underline this pass already paints.
func TestInlineMessageRendersAfterLine(t *testing.T) {
	a, path := appWithFile(t, "package main\n\nfunc oops() {}\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{diag(2, 5, 9, lsp.SeverityError, "undefined: oops")}})

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(120, 40)
	a.width, a.height = 120, 40
	a.draw()
	scr.Show()

	ex, ey, _, _ := a.editorRect()
	cells, w, _ := scr.GetContents()
	row := screenText(cells, w, ey+2)
	if !strings.Contains(row, "undefined: oops") {
		t.Fatalf("expected the inline message on the diagnostic's line, got %q", row)
	}

	// The message must start a couple of columns after the line's own text,
	// not glued onto it.
	tab := a.activeTabPtr()
	gut := tab.GutterWidth() + 1 // contentStart — see ScreenPos's doc comment
	lineEnd := ex + gut + tab.LineRuneLen(2)
	msgStart := strings.Index(row, "undefined: oops")
	if msgStart < lineEnd-ex+inlineMessageGap {
		t.Fatalf("message started at col %d, wanted at least %d columns after line end (%d)", msgStart, inlineMessageGap, lineEnd-ex)
	}

	// The underline this pass already paints must still be there.
	underlined := func(col int) bool {
		x := ex + gut + col
		y := ey + 2
		_, _, attr := cells[y*w+x].Style.Decompose()
		return attr&tcell.AttrUnderline != 0
	}
	for col := 5; col < 9; col++ {
		if !underlined(col) {
			t.Errorf("column %d should still be underlined", col)
		}
	}
}

// TestInlineMessageTruncatesRatherThanOverflows guards the narrow-pane case:
// a long message must be cut with an ellipsis rather than running past the
// editor rectangle or wrapping onto another row.
func TestInlineMessageTruncatesRatherThanOverflows(t *testing.T) {
	a, path := appWithFile(t, "x\n")
	long := "this is a very long diagnostic message that will never fit in a narrow pane at all"
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{diag(0, 0, 1, lsp.SeverityError, long)}})

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(40, 20)
	a.width, a.height = 40, 20
	a.draw()
	scr.Show()

	ex, ey, ew, _ := a.editorRect()
	cells, w, _ := scr.GetContents()
	row := screenText(cells, w, ey)

	if strings.Contains(row, long) {
		t.Fatalf("the full message must not fit verbatim in a narrow pane, got %q", row)
	}
	// Nothing of ours may render past the editor rectangle's right edge.
	for x := ex + ew; x < w; x++ {
		if _, _, attr := cells[ey*w+x].Style.Decompose(); attr&tcell.AttrDim != 0 {
			t.Fatalf("inline message overflowed the editor rect at x=%d", x)
		}
	}
}

// TestInlineMessageSkipsWhenTooNarrow pins the "never a two-word fragment"
// rule: with fewer than inlineMessageMinWidth columns free after the line,
// nothing should be drawn at all.
func TestInlineMessageSkipsWhenTooNarrow(t *testing.T) {
	a, path := appWithFile(t, "a line that almost fills a very narrow pane\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{diag(0, 0, 1, lsp.SeverityError, "should not appear")}})

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(50, 20)
	a.width, a.height = 50, 20
	a.draw()
	scr.Show()

	_, ey, _, _ := a.editorRect()
	cells, w, _ := scr.GetContents()
	row := screenText(cells, w, ey)
	if strings.Contains(row, "should not appear") {
		t.Fatalf("message should have been skipped for lack of room, got %q", row)
	}
}

// TestInlineMessageOnlyMostSevere covers the reduction step: with a hint and
// an error on the same line, only the error's message may be drawn.
func TestInlineMessageOnlyMostSevere(t *testing.T) {
	a, path := appWithFile(t, "package main\n\nfunc oops() {}\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path), diags: []lsp.Diagnostic{
		diag(2, 0, 4, lsp.SeverityHint, "minor hint message"),
		diag(2, 5, 9, lsp.SeverityError, "undefined: oops"),
	}})

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(120, 40)
	a.width, a.height = 120, 40
	a.draw()
	scr.Show()

	_, ey, _, _ := a.editorRect()
	cells, w, _ := scr.GetContents()
	row := screenText(cells, w, ey+2)
	if !strings.Contains(row, "undefined: oops") {
		t.Fatalf("expected the error's message, got %q", row)
	}
	if strings.Contains(row, "minor hint message") {
		t.Fatalf("the hint's message must not draw alongside the error's, got %q", row)
	}
}

// TestInlineMessageSkipsWrappedTabs pins the wrap-mode rule: with Tab.Wrap on,
// ScreenPos no longer maps one buffer line to one screen row, so the inline
// pass must skip rather than guess at a row.
func TestInlineMessageSkipsWrappedTabs(t *testing.T) {
	a, path := appWithFile(t, "package main\n\nfunc oops() {}\n")
	a.handleDiagnostics(&diagnosticsEvent{when: time.Now(), uri: lsp.URI(path),
		diags: []lsp.Diagnostic{diag(2, 5, 9, lsp.SeverityError, "undefined: oops")}})
	a.activeTabPtr().Wrap = true

	scr := a.screen.(tcell.SimulationScreen)
	scr.SetSize(120, 40)
	a.width, a.height = 120, 40
	a.draw() // must not panic even though the wrapped renderer changed row layout
	scr.Show()

	cells, w, h := scr.GetContents()
	for y := 0; y < h; y++ {
		if strings.Contains(screenText(cells, w, y), "undefined: oops") {
			t.Fatalf("inline message must not draw for a wrapped tab, found it on row %d", y)
		}
	}
}

// TestLSPCallsAreNilSafe keeps the whole feature optional: with no server
// available every hook must be a no-op rather than a crash.
func TestLSPCallsAreNilSafe(t *testing.T) {
	a, path := appWithFile(t, "package main\n")
	a.lsp = nil
	a.lspDidOpen(path, "x")
	a.lspDidChange(path, "x")
	a.lspDidSave(path, "x")
	a.lspDidClose(path)
	a.maybeSyncLSP()
	if got := a.diagnosticStatus(); got != "" {
		t.Errorf("no server should mean no status, got %q", got)
	}
}

// hugeDiagnosticApp is an app on a many-line file whose single diagnostic spans
// lines 0..spanEnd, scrolled to the middle so the viewport sits well inside it.
func hugeDiagnosticApp(tb *testing.T, lines, spanEnd int) *App {
	tb.Helper()
	var sb strings.Builder
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&sb, "\tx := %d // %s\n", i, strings.Repeat("abcdefghij", 10))
	}
	root := tb.TempDir()
	path := filepath.Join(root, "big.go")
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		tb.Fatal(err)
	}
	a := newTestApp(tb, root)
	a.openFile(path)
	a.diagnostics = map[string][]lsp.Diagnostic{path: {{
		Severity: lsp.SeverityError,
		Message:  "spans most of the file",
		Range: lsp.Range{
			Start: lsp.Position{Line: 0, Character: 0},
			End:   lsp.Position{Line: spanEnd, Character: 3},
		},
	}}}
	a.activeTabPtr().ScrollY = lines / 2
	return a
}

// TestDrawDiagnosticsHugeSpanBenchmark measures the underline pass for one
// diagnostic spanning 5000 lines, via testing.Benchmark so the app can be built
// with the *testing.T helpers. Before the viewport clip it walked every column
// of every one of those lines, calling ScreenPos (two []rune conversions and two
// LineVisualCol scans) per cell; now it touches only visible rows. Opt-in
// (HERDR_BENCH=1) because it is a measurement, not an assertion:
//
//	HERDR_BENCH=1 go test ./internal/app -run HugeSpanBenchmark -v
func TestDrawDiagnosticsHugeSpanBenchmark(t *testing.T) {
	if os.Getenv("HERDR_BENCH") == "" {
		t.Skip("set HERDR_BENCH=1 to measure")
	}
	a := hugeDiagnosticApp(t, 6000, 5000)
	a.draw()
	res := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			a.drawDiagnostics()
		}
	})
	t.Logf("drawDiagnostics, 5000-line span: %d ns/op (%d iterations)", res.NsPerOp(), res.N)
}

// TestDrawDiagnosticsClipsToViewport pins the behaviour the clip must keep: with
// a multi-line diagnostic spanning far past the viewport, exactly the visible
// rows are underlined (read off the rendered screen, not recomputed).
func TestDrawDiagnosticsClipsToViewport(t *testing.T) {
	a := hugeDiagnosticApp(t, 400, 390)
	a.draw()
	a.screen.Show()
	scr := a.screen.(tcell.SimulationScreen)
	cells, w, _ := scr.GetContents()
	ex, ey, ew, eh := a.editorRect()
	tab := a.activeTabPtr()
	gut := tab.GutterWidth() + 1

	underlinedRows := 0
	for dy := 0; dy < eh; dy++ {
		// Column 0 of each row is the leading tab: visual col 0..3 of the line.
		_, _, attr := cells[(ey+dy)*w+ex+gut].Style.Decompose()
		if attr&tcell.AttrUnderline != 0 {
			underlinedRows++
		}
	}
	if underlinedRows != eh {
		t.Errorf("underlined %d of %d visible rows; the span covers all of them", underlinedRows, eh)
	}
	// Nothing painted past the editor's right edge (the splitter/gutter side
	// belongs to other panes).
	for dy := 0; dy < eh; dy++ {
		x := ex + ew
		if x >= w {
			break
		}
		if _, _, attr := cells[(ey+dy)*w+x].Style.Decompose(); attr&tcell.AttrUnderline != 0 {
			t.Fatalf("underline leaked past the editor's right edge on row %d", dy)
		}
	}
}

// TestDrawDiagnosticsAgreesWithScreenPos cross-checks the per-line column walk
// against Tab.ScreenPos on a line with hard tabs and multi-byte runes: every cell
// ScreenPos says a column occupies must be underlined, and no other cell on
// the row may be. ScreenPos is the independent oracle here, so the optimised
// walk cannot drift from the geometry the cursor uses.
func TestDrawDiagnosticsAgreesWithScreenPos(t *testing.T) {
	a, path := appWithFile(t, "\t\tfoo\téü bar baz\n")
	a.diagnostics = map[string][]lsp.Diagnostic{path: {
		diag(0, 2, 12, lsp.SeverityError, "mixed"),
	}}
	a.activeTabPtr().ScrollX = 1
	a.draw()
	a.screen.Show()
	scr := a.screen.(tcell.SimulationScreen)
	cells, w, _ := scr.GetContents()
	ex, ey, ew, eh := a.editorRect()
	tab := a.activeTabPtr()

	want := map[int]bool{}
	for col := 2; col < 12; col++ {
		if dx, dy, ok := tab.ScreenPos(0, col, ew, eh); ok && dy == 0 {
			want[ex+dx] = true
		}
	}
	for x := ex; x < ex+ew; x++ {
		_, _, attr := cells[ey*w+x].Style.Decompose()
		got := attr&tcell.AttrUnderline != 0
		if got != want[x] {
			t.Errorf("x=%d underlined=%v, ScreenPos says %v", x, got, want[x])
		}
	}
}

// TestWideDiagnosticSpan locates the rendered emoji before checking the underline.
func TestWideDiagnosticSpan(t *testing.T) {
	for _, wrap := range []bool{false, true} {
		prefix := "a"
		if wrap {
			prefix = strings.Repeat("a", 16)
		}
		a, path := appWithFile(t, prefix+"😀z\n")
		a.sidebarShown = false
		a.width, a.height = 24, 10
		a.screen.(tcell.SimulationScreen).SetSize(a.width, a.height)
		a.activeTabPtr().Wrap = wrap
		a.diagnostics = map[string][]lsp.Diagnostic{path: {
			diag(0, len(prefix), len(prefix)+2, lsp.SeverityError, ""),
		}}
		a.draw()
		a.screen.Show()
		cells, w, _ := a.screen.(tcell.SimulationScreen).GetContents()
		ex, ey, ew, eh := a.editorRect()
		first, next := -1, -1
		for y := ey; y < ey+eh; y++ {
			for x := ex; x < ex+ew; x++ {
				i := y*w + x
				runes := cells[i].Runes
				if len(runes) == 0 {
					continue
				}
				switch runes[0] {
				case '😀':
					first = i
				case 'z':
					next = i
				}
			}
		}
		if first < 0 || next != first+2 {
			t.Errorf("wrap=%t: emoji at %d, z at %d", wrap, first, next)
		}
		if wrap && first/w <= ey {
			t.Error("expected the emoji to wrap to a continuation row")
		}
		for y := ey; y < ey+eh; y++ {
			for x := ex; x < ex+ew; x++ {
				i := y*w + x
				_, _, st, _ := a.screen.GetContent(x, y)
				_, _, attrs := st.Decompose()
				if (attrs&tcell.AttrUnderline != 0) != (i == first || i == first+1) {
					t.Errorf("wrap=%t: incorrect underline at (%d,%d)", wrap, x, y)
				}
			}
		}
	}
}
