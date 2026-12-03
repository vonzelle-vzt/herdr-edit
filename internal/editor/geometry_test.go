// =============================================================================
// File: internal/editor/geometry_test.go
// Author: Vonzelle Brown
// Created: 2026-07-30
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package editor

import (
	"fmt"
	"testing"

	"github.com/gdamore/tcell/v2"

	"github.com/cloudmanic/spice-edit/internal/theme"
)

// TestWideGlyphGeometry checks rendered glyphs, mouse targets, and the hardware cursor.
func TestWideGlyphGeometry(t *testing.T) {
	for _, wrap := range []bool{false, true} {
		for _, contentW := range []int{2, 3, 5, 12} {
			t.Run(fmt.Sprintf("wrap=%t/width=%d", wrap, contentW), func(t *testing.T) {
				const h = 10
				tab := &Tab{Buffer: NewBuffer("a世界b\nx😀y\n"), Wrap: wrap}
				w := tab.GutterWidth() + 1 + contentW
				for line, text := range []string{"a世界b", "x😀y"} {
					for col, r := range []rune(text) {
						scr := newSimScreen(t, w, h)
						tab.Cursor = Position{Line: line, Col: col}
						tab.Anchor = tab.Cursor
						tab.EnsureVisible(w, h)
						tab.Render(scr, theme.Default(), 0, 0, w, h)
						scr.Show()
						cells, _, _ := scr.GetContents()
						found := -1
						for i, c := range cells {
							if len(c.Runes) > 0 && c.Runes[0] == r {
								found = i
								break
							}
						}
						dx, dy, visible := tab.ScreenPos(line, col, w, h)
						x, y, cursor := scr.GetCursor()
						if found < 0 || !visible || !cursor || dx != found%w || dy != found/w || x != dx || y != dy {
							t.Errorf("%q landed at cell %d, ScreenPos=(%d,%d,%t), cursor=(%d,%d,%t)", r, found, dx, dy, visible, x, y, cursor)
						} else {
							_, _, _, span := scr.GetContent(x, y)
							for cell := 0; cell < span; cell++ {
								if p, ok := tab.HitTest(x+cell, y, w, h); !ok || p != tab.Cursor {
									t.Errorf("%q cell %d clicked at %+v, want %+v", r, cell, p, tab.Cursor)
								}
							}
						}
						scr.Fini()
					}
				}
			})
		}
	}
}

// TestWideGlyphClipping keeps partial glyphs blank and leaves neighboring cells in place.
func TestWideGlyphClipping(t *testing.T) {
	for _, tc := range []struct {
		name          string
		wrap          bool
		width, scroll int
		want          string
	}{
		{"right", false, 2, 0, "a "},
		{"left", false, 3, 2, " b "},
		{"too narrow", true, 1, 0, "a b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tab := &Tab{Buffer: NewBuffer("a界b"), Wrap: tc.wrap, ScrollX: tc.scroll}
			start := tab.GutterWidth() + 1
			scr := newSimScreen(t, start+tc.width+2, 4)
			defer scr.Fini()
			tab.Render(scr, theme.Default(), 0, 0, start+tc.width, 4)
			scr.Show()
			cells, w, _ := scr.GetContents()
			for i, want := range tc.want {
				x, y := start+i%tc.width, i/tc.width
				got := cells[y*w+x].Runes
				if len(got) != 1 || got[0] != want {
					t.Errorf("cell (%d,%d) = %q, want %q", x, y, got, want)
				}
			}
		})
	}
}

// TestWideGlyphSelectionAndTabStop checks the reserved cell and the next tab stop.
func TestWideGlyphSelectionAndTabStop(t *testing.T) {
	for _, wrap := range []bool{false, true} {
		tab := &Tab{Buffer: NewBuffer("ab界\tz\n"), Wrap: wrap,
			Cursor: Position{Col: 3}, Anchor: Position{Col: 2}}
		th := theme.Default()
		scr := newSimScreen(t, 30, 4)
		tab.Render(scr, th, 0, 0, 30, 4)
		scr.Show()
		cells, w, _ := scr.GetContents()
		start, wide, next := -1, -1, -1
		for x, c := range cells[:w] {
			if len(c.Runes) == 0 {
				continue
			}
			switch c.Runes[0] {
			case 'a':
				start = x
			case '界':
				wide = x
			case 'z':
				next = x
			}
		}
		if start < 0 || wide < 0 || next-start != 8 {
			t.Errorf("wrap=%t: a=%d 界=%d z=%d, want z at second tab stop", wrap, start, wide, next)
		}
		// tcell skips writing the trailing front cell. Inspect the backing
		// style there, which overlays also use when repainting.
		for x := start; start >= 0 && x < w; x++ {
			_, _, st, _ := scr.GetContent(x, 0)
			_, bg, _ := st.Decompose()
			if (bg == th.Selection) != (x == wide || x == wide+1) {
				t.Errorf("wrap=%t: selection at x=%d has background %v", wrap, x, bg)
			}
		}
		tab.SetFindQuery("界")
		tab.Render(scr, th, 0, 0, 30, 4)
		for x := start; start >= 0 && x < w; x++ {
			_, _, st, _ := scr.GetContent(x, 0)
			_, bg, _ := st.Decompose()
			if (bg == th.FindCurrent) != (x == wide || x == wide+1) {
				t.Errorf("wrap=%t: find at x=%d has background %v", wrap, x, bg)
			}
		}
		scr.Fini()
	}
}

// TestEnsureVisibleAfterWideGlyphs checks the cursor against the glyph it follows.
func TestEnsureVisibleAfterWideGlyphs(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("世界😀z tail"), Cursor: Position{Col: 3}}
	w := tab.GutterWidth() + 1 + 5
	scr := newSimScreen(t, w, 4)
	defer scr.Fini()
	tab.EnsureVisible(w, 4)
	tab.Render(scr, theme.Default(), 0, 0, w, 4)
	scr.Show()
	x, y, visible := scr.GetCursor()
	cells, _, _ := scr.GetContents()
	if !visible || len(cells[y*w+x].Runes) == 0 || cells[y*w+x].Runes[0] != 'z' {
		t.Fatalf("cursor (%d,%d,%t) did not land on visible z", x, y, visible)
	}
}

// TestScreenPos_ExpandsTabs pins the bug a real render exposed: col is a RUNE
// index but the screen is measured in CELLS, and a hard tab is not one cell.
// Treating them as interchangeable put the diagnostic underline on the wrong
// characters and made the inline message overwrite the end of the line, on any
// tab-indented line — which is most Go source.
//
// Expected values are gut+1 (contentStart), not gut — see ScreenPos's own
// comment: Render's contentX reserves one extra cell past the gutter for the
// number/code separator, confirmed against a real tcell.SimulationScreen.
func TestScreenPos_ExpandsTabs(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("\tw.Write(x)\n"), IndentUnit: "\t"}
	contentStart := tab.GutterWidth() + 1

	// Rune 0 is the tab itself: it starts where the text content starts.
	if dx, _, ok := tab.ScreenPos(0, 0, 200, 50); !ok || dx != contentStart {
		t.Fatalf("rune 0 -> dx=%d, want %d", dx, contentStart)
	}
	// Rune 1 is the 'w', which sits AFTER the expanded tab, not one cell in.
	dx, _, ok := tab.ScreenPos(0, 1, 200, 50)
	if !ok {
		t.Fatal("rune 1 not visible")
	}
	if want := contentStart + TabStop; dx != want {
		t.Fatalf("rune 1 (after a tab) -> dx=%d, want %d — the tab was not expanded", dx, want)
	}
	// End of line: the tab plus every following rune.
	runes := []rune("\tw.Write(x)")
	endDx, _, _ := tab.ScreenPos(0, len(runes), 200, 50)
	if want := contentStart + TabStop + (len(runes) - 1); endDx != want {
		t.Fatalf("end of line -> dx=%d, want %d", endDx, want)
	}
}

// TestScreenPos_AgreesWithNoTabs guards that the fix did not change the
// tab-free case, which is the overwhelming majority of lines.
func TestScreenPos_AgreesWithNoTabs(t *testing.T) {
	tab := &Tab{Buffer: NewBuffer("plain line here\n"), IndentUnit: "    "}
	contentStart := tab.GutterWidth() + 1
	for col := 0; col <= 15; col++ {
		dx, _, ok := tab.ScreenPos(0, col, 200, 50)
		if !ok {
			t.Fatalf("col %d not visible", col)
		}
		if dx != contentStart+col {
			t.Fatalf("col %d -> dx=%d, want %d", col, dx, contentStart+col)
		}
	}
}

// TestScreenPos_MatchesRenderedGlyphs is an INDEPENDENT check of ScreenPos,
// written without reference to its formula: it renders a tab, finds where a
// known token's glyphs ACTUALLY landed by scanning the screen, and compares
// that against what ScreenPos claims. The fixture is tab-indented, where a
// rune index and a screen cell diverge.
//
// 🔴 This exists because the two tests above cannot catch the bug that shipped.
// They assert ScreenPos against a restatement of its own arithmetic, so when
// contentStart was GutterWidth() instead of GutterWidth()+1 they passed while
// EVERY overlay in the editor — diagnostic underlines, Error Lens messages,
// inline blame, the completion popup anchor — drew one column left of its text
// on every line. Same family as the geometry constants and the panel-label
// list: an oracle that restates the thing it checks cannot police it. Reading
// rendered glyphs is the only assertion here that is independent of the code
// under test, and it reports "off by N" against the old formula.
func TestScreenPos_MatchesRenderedGlyphs(t *testing.T) {
	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer scr.Fini()
	scr.SetSize(60, 10)

	tab := &Tab{Buffer: &Buffer{Lines: []string{
		"package main",
		"\tZZZZ := 1",
	}}}
	th := theme.Default()
	tab.Render(scr, th, 0, 0, 60, 10)
	scr.Show()

	cells, w, _ := scr.GetContents()

	// Where did the Z run actually land on row 1?
	firstZ := -1
	for x := 0; x < w; x++ {
		if cells[1*w+x].Runes[0] == 'Z' {
			firstZ = x
			break
		}
	}
	if firstZ < 0 {
		t.Fatal("probe fixture never rendered: no Z glyph on row 1")
	}

	// Rune index of the first Z on that line is 1 (index 0 is the hard tab).
	dx, dy, ok := tab.ScreenPos(1, 1, 60, 10)
	if !ok {
		t.Fatal("ScreenPos reported the position invisible")
	}
	t.Logf("rendered first Z at column %d; ScreenPos says %d (row %d)", firstZ, dx, dy)
	if dx != firstZ {
		t.Fatalf("ScreenPos is off by %d: says column %d, glyph is at %d", dx-firstZ, dx, firstZ)
	}
	if dy != 1 {
		t.Fatalf("ScreenPos row = %d, want 1", dy)
	}
}
