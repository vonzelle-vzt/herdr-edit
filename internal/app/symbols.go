// =============================================================================
// File: internal/app/symbols.go
// Author: Vonzelle Brown
// Created: 2026-07-30
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

// symbols.go wires the last three LSP requests: the outline (Esc i), code
// actions (Esc l — a lightbulb, like VS Code's), and signature help, which is
// folded into hover rather than given a key of its own.
//
// 🔴 As always here, the request was the easy half. This fork has shipped a
// complete, tested, capability-advertised LSP method with no call site three
// separate times. symbols_test.go asserts both new leader keys resolve and both
// menu rows exist, so a fourth cannot happen quietly.
//
// Signature help has no key because it has no moment of its own: you want it
// while your cursor is inside a call, which is exactly when you would reach for
// hover. Esc h now answers with both when both apply.

package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudmanic/spice-edit/internal/lsp"
)

// symbolsEvent and codeActionsEvent deliver their answers as posted events,
// like every other LSP action here.
type symbolsEvent struct {
	syms []lsp.Symbol
	when time.Time
}

// When reports when the document symbols were posted.
func (e *symbolsEvent) When() time.Time { return e.when }

type codeActionsEvent struct {
	actions []lsp.CodeAction
	when    time.Time
}

// When reports when the code actions were posted.
func (e *codeActionsEvent) When() time.Time { return e.when }

// workspaceSymbolsEvent delivers a workspace/symbol answer, like symbolsEvent
// does for the file-local outline.
type workspaceSymbolsEvent struct {
	syms []lsp.Symbol
	when time.Time
}

// When reports when the workspace symbols were posted.
func (e *workspaceSymbolsEvent) When() time.Time { return e.when }

// menuOutline asks for the file's symbols. Bound to Esc i.
func (a *App) menuOutline() {
	a.closeMenu()
	tab := a.activeTabPtr()
	if tab == nil || tab.Path == "" {
		return
	}
	path := tab.Path
	mgr := a.lsp
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		syms, err := mgr.DocumentSymbol(ctx, path)
		if err != nil {
			syms = nil
		}
		a.post(&symbolsEvent{syms: syms, when: time.Now()})
	}()
	a.flash("Reading outline…")
}

// handleSymbols turns the outline into bookmarks-style navigation by loading it
// into the command palette, which already does fuzzy search, keyboard selection
// and mouse clicks. A bespoke symbol picker would be a third list widget in this
// editor doing what the other two already do.
func (a *App) handleSymbols(e *symbolsEvent) {
	if len(e.syms) == 0 {
		a.flash("No symbols — the language server may not support an outline here")
		return
	}
	tab := a.activeTabPtr()
	if tab == nil {
		return
	}
	path := tab.Path
	cmds := make([]paletteCommand, 0, len(e.syms))
	for _, s := range e.syms {
		line := s.Line
		label := strings.Repeat("  ", s.Depth) + s.Name
		detail := lsp.SymbolKindName(s.Kind)
		if s.Detail != "" {
			detail = s.Detail
		}
		cmds = append(cmds, paletteCommand{
			label:    label,
			shortcut: detail,
			enabled:  alwaysTrue,
			action: func(app *App) {
				if t := app.activeTabPtr(); t == nil || t.Path != path {
					app.openFile(path)
				}
				if t := app.activeTabPtr(); t != nil {
					t.MoveCursorTo(posAtLine(line), false)
				}
			},
		})
	}
	a.openPaletteWith(cmds, "Go to symbol")
}

// menuWorkspaceSymbol prompts for a symbol name and searches every running
// language server for it — VS Code's Ctrl+T. Bound to Esc I (shift-i),
// mirroring Esc i's file-local outline.
//
// 🔴 Servers start LAZILY, on the first file of a matching language (see
// registry.go). Before any Go file has been opened, Running() is empty, a
// query would fan out to nothing, and the picker would show no results —
// indistinguishable from "your symbol does not exist". Checking Running()
// here, before the prompt even opens, turns that silent failure into an
// explicit message.
func (a *App) menuWorkspaceSymbol() {
	a.closeMenu()
	if a.lsp == nil || len(a.lsp.Running()) == 0 {
		a.flash("No language server is running yet — open a file first")
		return
	}
	a.openPrompt("Go to symbol in workspace", "symbol name", "", (*App).workspaceSymbolSubmit)
}

// workspaceSymbolSubmit runs the prompt's query on a goroutine and posts the
// answer back, the same discipline every other LSP action here follows:
// calling the manager inline would block Run's PollEvent loop on however long
// every running server takes to answer.
func (a *App) workspaceSymbolSubmit(query string) {
	mgr := a.lsp
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		syms, err := mgr.WorkspaceSymbol(ctx, query)
		if err != nil {
			syms = nil
		}
		a.post(&workspaceSymbolsEvent{syms: syms, when: time.Now()})
	}()
	a.flash("Searching workspace…")
}

// handleWorkspaceSymbols presents workspace/symbol results through the
// palette, the same reuse handleSymbols relies on for the file-local outline.
// Each row shows which file the symbol lives in, since results can span the
// whole project rather than one open tab; selecting one opens that file and,
// when the server actually sent a line, moves the cursor to it.
func (a *App) handleWorkspaceSymbols(e *workspaceSymbolsEvent) {
	if len(e.syms) == 0 {
		a.flash("No matching symbols")
		return
	}
	cmds := make([]paletteCommand, 0, len(e.syms))
	for _, s := range e.syms {
		path := lsp.PathFromURI(s.URI)
		line := s.Line
		lineUnknown := s.LineUnknown
		lineLabel := "?"
		if !lineUnknown {
			lineLabel = strconv.Itoa(line + 1) // display is 1-based; the protocol is 0-based
		}
		where := filepath.Base(path)
		if where == "" || where == "." {
			where = "?"
		}
		shortcut := where + ":" + lineLabel
		if kind := lsp.SymbolKindName(s.Kind); kind != "" {
			shortcut = kind + "  " + shortcut
		}
		cmds = append(cmds, paletteCommand{
			label:    s.Name,
			shortcut: shortcut,
			enabled:  alwaysTrue,
			action: func(app *App) {
				if path == "" {
					app.flash("Could not resolve that symbol's file")
					return
				}
				if t := app.activeTabPtr(); t == nil || t.Path != path {
					app.openFile(path)
				}
				if lineUnknown {
					return
				}
				if t := app.activeTabPtr(); t != nil {
					t.MoveCursorTo(posAtLine(line), false)
				}
			},
		})
	}
	a.openPaletteWith(cmds, "Go to symbol in workspace")
}

// menuCodeActions asks what can be fixed at the cursor. Bound to Esc l — the
// lightbulb, which is the icon VS Code uses for exactly this.
func (a *App) menuCodeActions() {
	a.closeMenu()
	path, pos, ok := a.lspCursorPos()
	if !ok {
		a.flash("No language server for this file")
		return
	}
	rng := lsp.Range{Start: pos, End: pos}
	// Only the diagnostics that actually cover the cursor: servers key their
	// quick fixes off them, so sending the whole file offers fixes for problems
	// somewhere else entirely.
	var here []lsp.Diagnostic
	for _, d := range a.diagnosticsFor(path) {
		if d.Range.Start.Line == pos.Line {
			here = append(here, d)
		}
	}
	mgr := a.lsp
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		actions, err := mgr.CodeAction(ctx, path, rng, here)
		if err != nil {
			actions = nil
		}
		a.post(&codeActionsEvent{actions: actions, when: time.Now()})
	}()
	a.flash("Looking for fixes…")
}

// handleCodeActions offers the fixes through the palette and applies the chosen
// one with the same disk-writing path a rename uses.
//
// Actions this editor cannot run (command-only, disabled, resource operations)
// are listed anyway, labelled unavailable; choosing one flashes the reason. A
// silent drop would read as "the server found nothing to fix".
func (a *App) handleCodeActions(e *codeActionsEvent) {
	if len(e.actions) == 0 {
		a.flash("No fixes available here")
		return
	}
	cmds := make([]paletteCommand, 0, len(e.actions))
	for _, act := range e.actions {
		act := act
		label := act.Title
		// The marker goes FIRST. The palette truncates a long label to make room
		// for the kind on the right, and gopls kinds such as
		// source.toggleCompilerOptDetails are long, so a trailing "(unavailable)"
		// was the part cut off and a command-only action looked runnable.
		if act.Unavailable != "" {
			label = "(unavailable) " + label
		}
		cmds = append(cmds, paletteCommand{
			label:    label,
			shortcut: act.Kind,
			enabled:  alwaysTrue,
			action:   func(app *App) { app.runCodeAction(act) },
		})
	}
	a.openPaletteWith(cmds, "Fix")
}

// runCodeAction carries out one chosen action: refuse it with a reason when it
// is unavailable or would clobber unsaved work, otherwise apply its edit.
//
// "Unsaved work" means ANY open tab the edit touches, not just the active one:
// a fix can edit another open file, which is then reloaded from disk.
func (a *App) runCodeAction(act lsp.CodeAction) {
	if act.Unavailable != "" {
		a.flash(act.Title + " — " + act.Unavailable)
		return
	}
	if t := a.activeTabPtr(); t != nil && t.Dirty {
		a.flash("Save first — a fix rewrites files on disk")
		return
	}
	for _, t := range a.tabs {
		if _, touched := act.Edits[t.Path]; touched && t.Dirty {
			a.flash("Save " + filepath.Base(t.Path) + " first — a fix rewrites files on disk")
			return
		}
	}
	files, count, err := applyWorkspaceEdits(act.Edits)
	if err != nil {
		a.flash("Fix failed: " + err.Error())
		return
	}
	for _, t := range a.tabs {
		if t.Path == "" || t.Synthetic {
			continue
		}
		if _, touched := act.Edits[t.Path]; touched {
			_ = t.Reload()
		}
	}
	a.refreshGitStatus()
	msg := fmt.Sprintf("%s — %d edit(s) in %d file(s)", act.Title, count, files)
	if act.Command != "" {
		msg += " (the server's follow-up command " + act.Command + " was not run)"
	}
	a.flash(msg)
}

// hasLSPFile gates the menu rows that need a language server.
func (a *App) hasLSPFile() bool {
	t := a.activeTabPtr()
	return t != nil && t.Path != "" && !t.IsImage() && !t.Synthetic
}
