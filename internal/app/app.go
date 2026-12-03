// =============================================================================
// File: internal/app/app.go
// Author: Spicer Matthews <spicer@cloudmanic.com>
// Created: 2026-04-29
// Copyright: 2026 Cloudmanic, LLC. All rights reserved.
// =============================================================================

// Package app is the editor's top-level glue: it owns the tcell screen,
// the file tree, the open tabs, and the event loop. The drawing is split
// into four panels (sidebar / tab bar / editor body / status bar) and the
// mouse dispatcher routes presses, drags, and wheel events to whichever
// panel the cursor is over.
//
// The editor is mouse-first by design — there are no Ctrl-keyed shortcuts
// because they collide with terminal flow control (Ctrl-S/Q) and tmux/zellij
// prefixes. Instead, every action lives behind a click on the ≡ icon at
// the top-left of the tab bar, which opens a centered modal of actions.
package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gdamore/tcell/v2"

	"github.com/cloudmanic/spice-edit/internal/clipboard"
	"github.com/cloudmanic/spice-edit/internal/customactions"
	"github.com/cloudmanic/spice-edit/internal/dap"
	"github.com/cloudmanic/spice-edit/internal/editor"
	"github.com/cloudmanic/spice-edit/internal/filetree"
	"github.com/cloudmanic/spice-edit/internal/finder"
	"github.com/cloudmanic/spice-edit/internal/icons"
	"github.com/cloudmanic/spice-edit/internal/lsp"
	"github.com/cloudmanic/spice-edit/internal/spiceconfig"
	"github.com/cloudmanic/spice-edit/internal/state"
	"github.com/cloudmanic/spice-edit/internal/theme"
	"github.com/cloudmanic/spice-edit/internal/version"
)

// Layout, behavior, and feel constants. Constants instead of config —
// the editor is opinionated by design.
const (
	defaultSidebarWidth = 30
	minSidebarWidth     = 18
	minEditorAfterDrag  = 40

	// minWidth / minHeight are the point below which the editor genuinely cannot render anything
	// useful and shows the "too small" notice instead.
	//
	// These used to be 50x24, which made a side panel painful: the file tree alone is a fixed 30
	// columns, so a 50-column panel left 20 for code, and dragging one column narrower replaced
	// the whole editor with "Window too small - please resize". A panel was only usable inside a
	// narrow band and gave no hint which way to go.
	//
	// The fix is to degrade instead of refusing, so these floors only have to cover a bare editor:
	// enough columns for line numbers plus some code, and enough rows for the tab bar, one line,
	// and the status bar.
	minWidth  = 24
	minHeight = 8

	// treeNeeds is the total width below which the file tree cannot be shown at all: even at its
	// own minimum it would leave the editor under minWidth. Above it the tree NARROWS rather than
	// vanishing — see maxSidebarWidth.
	//
	// This replaced a flat `sidebarNeeds = 76`, which hid the tree outright below 76 columns and
	// took the "degrade, never refuse" rule only half way. A file explorer pane is most useful
	// exactly where it was being switched off: sitting beside an agent in a herdr split, where the
	// pane is 60-odd columns because the agent needs the rest. That rendered a hamburger and the
	// words "click open from the tree" with no tree in sight. The tree now gives up columns down to
	// minSidebarWidth before it gives up existing.
	treeNeeds = minSidebarWidth + minWidth

	// maxAutoSidebarNum/Den bound the AUTO-FIT width as a fraction of the pane (1/3, close to what
	// VS Code gives its explorer by default). A dragged width is not subject to this: it is an
	// explicit choice, and maxSidebarWidth already stops it starving the editor.
	//
	// This was 2/5, and combined with fitting the LONGEST row it produced the opposite of the goal:
	// one 34-character filename in an expanded folder pushed the sidebar to 38% of the pane and held
	// it against this ceiling, so resizing appeared to do nothing at all.
	maxAutoSidebarNum = 1
	maxAutoSidebarDen = 3

	// autoSidebarPercentile is the share of expanded rows the auto-fit tries to show in full. Below
	// 100 on purpose: a handful of very long deep filenames must not set the width for the folder
	// names you actually navigate by.
	autoSidebarPercentile = 85

	statusFlashFor = 3 * time.Second
	doubleClickMs  = 500 * time.Millisecond
	doubleEscMs    = 500 * time.Millisecond
	wheelLines     = 3
	wheelCols      = 6 // horizontal step per WheelLeft/WheelRight event

	// modifierStickyWindow is how long a previously-seen Shift modifier
	// state is allowed to persist forward onto the next wheel event.
	// Some terminals (Zellij + macOS Terminal among them) emit the
	// Shift state as a separate ButtonNone+Shift event right before
	// firing the WheelUp/WheelDown without the modifier — so without
	// this carry-forward, shift+wheel reads as plain wheel. 250ms is
	// long enough to bridge the gap and short enough that releasing
	// Shift before scrolling reliably reverts to vertical scroll.
	modifierStickyWindow = 250 * time.Millisecond

	// treeRefreshInterval is how often the background goroutine kicks off
	// a file-tree reload so the sidebar stays in sync with on-disk changes
	// made by other tools (git, mv, another tmux pane, etc.). 10s feels
	// "fresh enough" while costing only a handful of ReadDir syscalls.
	treeRefreshInterval = 10 * time.Second

	// menuButtonWidth is how many cells the ≡ icon occupies at the top-left
	// of the tab bar. Tabs render starting just after it.
	menuButtonWidth = 4

	// modalWidth is the action modal's column count. Sized to comfortably
	// fit the longest dynamic label — "Rename folder (subdir/)" with a
	// folder name up to maxLabelSuffix runes — plus the leading "▸ "
	// chevron and one cell of right padding. Very long custom-action
	// labels will still clip but won't break layout. Height is computed
	// dynamically from the visible groups — see menuLayout.
	modalWidth = 48

	// maxLabelSuffix is the rune budget that newFileLabel /
	// renameFolderLabel / deleteFolderLabel use when truncating their
	// "(in subdir/)" / "(subdir/)" suffix. Pinned alongside modalWidth
	// so the two stay in lockstep — bumping the modal without bumping
	// the suffix budget leaves dead space, and shrinking the modal
	// without shrinking the suffix budget reintroduces the overflow
	// bug where folder names bled into the editor underneath.
	maxLabelSuffix = 30

	// autoScrollTick is how often the auto-scroll goroutine emits a tick
	// while the user is drag-selecting with the cursor parked outside the
	// editor's vertical edges. ~16 ticks/sec feels responsive without
	// overshooting on small files.
	autoScrollTick = 60 * time.Millisecond
)

// autoScrollEvent is the custom tcell event our auto-scroll goroutine
// posts at autoScrollTick intervals while the user is drag-selecting past
// the top or bottom edge of the editor pane.
type autoScrollEvent struct {
	when time.Time
}

// When satisfies the tcell.Event interface.
func (e *autoScrollEvent) When() time.Time { return e.when }

// treeRefreshEvent is the custom tcell event the background tree-refresh
// goroutine posts every treeRefreshInterval. The main loop reacts by
// asking the file tree to re-read every loaded directory.
type treeRefreshEvent struct {
	when time.Time
}

// When satisfies the tcell.Event interface.
func (e *treeRefreshEvent) When() time.Time { return e.when }

// customActionDoneEvent is posted by runCustomAction when its background
// shell-out finishes. Carries the label and any error so the main loop
// can flash a sensible status message — running scp / ssh inline would
// freeze the UI for the duration of the network round-trip.
type customActionDoneEvent struct {
	when   time.Time
	label  string
	err    error
	output []byte // combined stdout+stderr from the action's shell run
}

// When satisfies the tcell.Event interface.
func (e *customActionDoneEvent) When() time.Time { return e.when }

// tabRect remembers where each tab was drawn so click handling can hit-test
// against the actual rendered geometry rather than re-deriving it.
type tabRect struct {
	Index    int
	X, Width int
	CloseX   int // Cell column of the × close button.
}

// clickRecord tracks the last mouse-press location and time so we can
// detect double-clicks (and select the word under the cursor).
type clickRecord struct {
	x, y int
	when time.Time
}

// menuItemDef describes one row in the action modal: the label shown to
// the user, the y-offset it lives at inside the modal, the action it runs
// when clicked, and a predicate that returns true when the action is
// applicable in the current context (so we can dim non-applicable rows).
//
// labelFor is an optional dynamic-label hook: when non-nil, drawMenu calls
// it instead of using the static label string. Used by toggle-style rows
// whose label depends on app state ("Show / Hide file explorer").
type menuItemDef struct {
	label    string
	relY     int
	shortcut string
	action   func(*App)
	enabled  func(*App) bool
	labelFor func(*App) string
	// visible, when non-nil, decides whether the item appears in the
	// menu at all (returning false drops the row entirely — not the
	// same as enabled, which renders the row greyed out). Used to
	// hide the sidebar toggle in single-file mode, where there's no
	// tree to show or hide.
	visible func(*App) bool
}

// builtinMenuGroups returns the editor's built-in action groups in
// display order. Custom actions loaded from
// ~/.config/spiceedit/actions.json get prepended as their own group
// in menuLayout — they're not included here so toggling them on or
// off doesn't require touching this table.
//
// Each group is rendered as a contiguous block; menuLayout interleaves
// dividers between groups and recomputes every relY. The relY field is
// left zero here on purpose — it gets stamped at layout time.
func builtinMenuGroups() [][]menuItemDef {
	return [][]menuItemDef{
		// Tab actions
		{
			{label: "Save", shortcut: "Esc s", action: (*App).menuSave, enabled: (*App).hasSavableTab},
			{label: "Save & close tab", action: (*App).menuSaveAndClose, enabled: (*App).hasSavableTab},
			{label: "Close tab", shortcut: "Esc w", action: (*App).menuClose, enabled: (*App).hasTab},
		},
		// History
		{
			{label: "Undo", shortcut: "Esc u", action: (*App).menuUndo, enabled: (*App).hasUndo},
			{label: "Redo", shortcut: "Esc r", action: (*App).menuRedo, enabled: (*App).hasRedo},
			{label: "Revert file", action: (*App).menuRevert, enabled: (*App).hasRevert},
		},
		// Search
		{
			{label: "Find in file", shortcut: "Esc f", action: (*App).menuFind, enabled: (*App).hasFindable},
			{label: "Replace in file", action: (*App).menuReplace, enabled: (*App).hasFindable},
			{label: "Find file in project", shortcut: "Esc p", action: (*App).menuFindFile, enabled: (*App).hasFinder},
			{label: "Search in workspace", shortcut: "Esc F", action: (*App).menuSearchInFiles, enabled: (*App).hasSearch},
			{label: "Run a command", shortcut: "Esc k", action: (*App).menuCommandPalette, enabled: alwaysTrue},
			{label: "Complete at cursor", shortcut: "Esc space", action: (*App).menuComplete, enabled: (*App).hasFindable},
			{label: "Go to symbol (outline)", shortcut: "Esc i", action: (*App).menuOutline, enabled: (*App).hasLSPFile},
			{label: "Go to symbol in workspace", shortcut: "Esc I", action: (*App).menuWorkspaceSymbol, enabled: alwaysTrue},
			{label: "Fix at cursor", shortcut: "Esc l", action: (*App).menuCodeActions, enabled: (*App).hasLSPFile},
			{label: "Show hover info", shortcut: "Esc h", action: (*App).menuHover, enabled: (*App).hasLSPServerFile},
			{label: "Go to definition", shortcut: "Esc d", action: (*App).menuGoToDefinition, enabled: (*App).hasLSPServerFile},
			{shortcut: "Esc z", action: (*App).menuToggleWrap, enabled: (*App).hasFindable, labelFor: (*App).wrapToggleLabel},
			{label: "Find references", shortcut: "Esc j", action: (*App).menuFindReferences, enabled: (*App).hasFileTab},
			{label: "Rename symbol", shortcut: "Esc y", action: (*App).menuRenameSymbol, enabled: (*App).hasFileTab},
			{label: "Language server status", action: (*App).menuLSPStatus, enabled: alwaysTrue},
			{label: "Problems", shortcut: "Esc ;", action: (*App).menuProblems, enabled: (*App).hasProblems},
			{label: "Next problem", shortcut: "Esc .", action: (*App).menuNextProblem, enabled: (*App).hasProblems},
			{label: "Previous problem", shortcut: "Esc ,", action: (*App).menuPrevProblem, enabled: (*App).hasProblems},
			{label: "Toggle bookmark", shortcut: "Esc m", action: (*App).menuToggleBookmark, enabled: (*App).hasFileTab},
			{label: "Next bookmark", shortcut: "Esc '", action: (*App).menuNextBookmark, enabled: (*App).hasBookmarks},
			{label: "Clear bookmarks", action: (*App).menuClearBookmarks, enabled: (*App).hasBookmarks},
			{label: "Go to location under cursor", shortcut: "Esc e", action: (*App).menuGoToLocation, enabled: (*App).hasJumpableTab},
			{label: "Open changes (diff)", shortcut: "Esc o", action: (*App).menuOpenChanges, enabled: (*App).hasFileTab},
			{shortcut: "Esc b", action: (*App).menuToggleInlineBlame, enabled: alwaysTrue, labelFor: (*App).inlineBlameLabel},
			{label: "Go to line", shortcut: "Esc g", action: (*App).menuGoToLine, enabled: (*App).hasFindable},
			{label: "Select all", shortcut: "Esc a", action: (*App).menuSelectAll, enabled: (*App).hasFindable},
		},
		// File actions
		{
			{shortcut: "Esc n", action: (*App).menuNewFile, enabled: alwaysTrue, labelFor: (*App).newFileLabel},
			{label: "Rename file", action: (*App).menuRename, enabled: (*App).hasFileTab},
			{label: "Delete file", action: (*App).menuDelete, enabled: (*App).hasFileTab},
			{action: (*App).menuRenameFolder, enabled: (*App).hasActiveSubfolder, labelFor: (*App).renameFolderLabel},
			{action: (*App).menuDeleteFolder, enabled: (*App).hasActiveSubfolder, labelFor: (*App).deleteFolderLabel},
			{label: "Copy relative path", action: (*App).menuCopyRelativePath, enabled: (*App).hasFileTab},
			{label: "Copy absolute path", action: (*App).menuCopyAbsolutePath, enabled: (*App).hasFileTab},
		},
		// Clipboard
		{
			{label: "Copy selection", action: (*App).menuCopy, enabled: (*App).hasSelection},
			{label: "Cut selection", action: (*App).menuCut, enabled: (*App).hasSelection},
			{label: "Paste", action: (*App).menuPaste, enabled: (*App).hasClipboard},
			{label: "Toggle line comment", shortcut: "Esc /", action: (*App).menuToggleLineComment, enabled: (*App).hasCommentableTab},
			{label: "Toggle block comment", action: (*App).menuToggleBlockComment, enabled: (*App).hasCommentableTab},
		},
		// View toggle
		{
			{shortcut: "Esc t", action: (*App).menuToggleSidebar, enabled: alwaysTrue, labelFor: (*App).sidebarToggleLabel, visible: (*App).hasTree},
			// No leader key: the free lowercase runes are reserved (c, x, v)
			// or taken, and this is a set-once switch, not a reflex.
			{label: "Toggle inline suggestions", action: (*App).menuToggleInlineSuggestions, enabled: alwaysTrue, labelFor: (*App).inlineSuggestionsLabel},
		},
		// Merge conflicts (fork). Every row is `visible`-gated on the active
		// tab actually being unmerged according to git, so this whole group —
		// divider included — is absent from the menu of a normal file. See
		// conflictMenuGroup (conflictview.go) for why that is not `enabled`.
		conflictMenuGroup(),
		// Debug (fork, Lane B stages 1-3) — edit-tracking breakpoint marks, a
		// real adapter that runs the program and stops on them, and everything
		// you do once it has stopped. Export still renders `break file:line`
		// for driving dlv/pdb/gdb by hand.
		//
		// 🔴 The rows themselves live in debugMenuGroup() (debugview.go) rather
		// than inline here, because they have TWO consumers: this menu and the
		// Esc 5 debug picker. A second hand-written copy in the picker would be
		// a second thing to forget, and the symptom would be an action that
		// exists on one surface and not the other.
		//
		// The picker's own row is appended here rather than being inside the
		// group, so the picker cannot list itself.
		append(debugMenuGroup(), menuItemDef{
			label: "Debug actions", shortcut: "Esc 5",
			action: (*App).menuDebugPicker, enabled: alwaysTrue,
		}),
		// Quit
		{
			{label: "Quit editor", shortcut: "Esc q", action: (*App).menuQuit, enabled: alwaysTrue},
		},
	}
}

// alwaysTrue is the default predicate for actions that are always applicable
// (currently just Quit — which has no preconditions).
func alwaysTrue(*App) bool { return true }

// menuLayout flattens the visible menu groups into a single ordered
// slice of items with relY positions assigned, plus the divider rows
// and the modal's total cell height. Custom actions (when configured)
// get spliced in as their own group right before the Quit row, so
// they sit at the bottom of the menu where the user reaches for
// "what do I do with this file" actions. Recomputed on every call —
// cheap, and lets the layout react when actions.json is reloaded
// mid-session.
func (a *App) menuLayout() (items []menuItemDef, dividers []int, modalHeight int) {
	groups := append([][]menuItemDef{}, builtinMenuGroups()...)
	if len(a.customActions) > 0 {
		ca := make([]menuItemDef, 0, len(a.customActions))
		for i := range a.customActions {
			i := i // capture
			// Custom actions are user-defined shell — we don't try to
			// guess from the command string whether it needs $FILE.
			// "Upgrade SpiceEdit" obviously doesn't; "Open on
			// computer" obviously does. Both should be runnable from
			// the menu; if a $FILE-dependent command is invoked with
			// no tab open it'll fail with a real error and our info
			// modal surfaces it. Better that than getting the
			// heuristic wrong half the time.
			ca = append(ca, menuItemDef{
				label:   a.customActions[i].Label,
				action:  func(app *App) { app.runCustomAction(i) },
				enabled: alwaysTrue,
			})
		}
		// Splice in just before the final group (Quit). builtinMenuGroups
		// guarantees Quit is last; if anyone reorders that, the test
		// pinning custom-actions placement catches it.
		quit := groups[len(groups)-1]
		groups = append(groups[:len(groups)-1], ca, quit)
	}

	// Drop items whose visibility predicate (if any) says they don't
	// belong here right now — e.g. single-file mode hides the sidebar
	// toggle because there's no tree to toggle. A group emptied by
	// filtering vanishes too, so we don't leave a hanging divider
	// between two surviving groups.
	visibleGroups := make([][]menuItemDef, 0, len(groups))
	for _, g := range groups {
		kept := make([]menuItemDef, 0, len(g))
		for _, it := range g {
			if it.visible != nil && !it.visible(a) {
				continue
			}
			kept = append(kept, it)
		}
		if len(kept) > 0 {
			visibleGroups = append(visibleGroups, kept)
		}
	}
	groups = visibleGroups

	// Title at relY 1, divider under it at relY 2, first item at relY 3.
	dividers = []int{2}
	y := 3
	for gi, g := range groups {
		for _, it := range g {
			it.relY = y
			items = append(items, it)
			y++
		}
		if gi < len(groups)-1 {
			dividers = append(dividers, y)
			y++
		}
	}
	// y now points at the bottom border row; height is one beyond.
	modalHeight = y + 1
	return items, dividers, modalHeight
}

// hasTree is the menu visibility predicate for tree-dependent rows.
// True when the file tree was built at startup; false in single-file
// mode, where we deliberately skipped tree construction to avoid
// indexing the working directory.
func (a *App) hasTree() bool {
	return a.tree != nil
}

// App is the editor's top-level state holder and event-loop owner.
type App struct {
	// debugInstance is this editor's debug-query address, assigned once on first use.
	debugInstance struct {
		once sync.Once
		id   string
	}
	screen tcell.Screen
	theme  theme.Theme

	rootDir   string
	tree      *filetree.Tree
	tabs      []*editor.Tab
	activeTab int

	// lsp owns the language servers for this project; diagnostics is the latest published set
	// per absolute path. Both nil when no server is available, which every call site tolerates.
	lsp            *lsp.Manager
	lspAvailable   bool
	diagnostics    map[string][]lsp.Diagnostic
	lspSentVersion map[string]uint64 // Buffer.Version each document was last synced at, to skip no-op syncs
	lspWakeArmed   bool              // a trailing-edge sync wake is scheduled (lspsync.go)
	lspWakeTimer   *time.Timer       // the armed wake, kept so shutdown can stop it (lifecycle.go)
	lspSyncedAt    time.Time

	// startRows maps start-page rows back to files so a click can open them. Rebuilt each draw.
	startRows []startRow

	// active publishes {file,line,col,root} to a well-known path so companion tools can follow
	// along. Nil-safe, debounced, and every failure is swallowed — see internal/state.
	active *state.Publisher

	// activeFolder is the directory the editor is currently "working
	// in" — the default target for New File from the main menu. It
	// updates whenever the user clicks a folder in the tree, opens a
	// file (parent dir wins), or right-clicks a folder. See
	// setActiveFolder for the single write path so the file tree's
	// matching highlight stays in sync.
	activeFolder string

	width, height int

	// sidebarShown controls whether the file explorer panel is visible.
	// When false the editor and tab bar fill the whole window.
	sidebarShown bool

	// sidebarWidth is the live width of the file-explorer block (file tree
	// + 1-cell splitter on its right edge), in screen cells. The user can
	// drag the splitter to change it within [minSidebarWidth, width-minEditorAfterDrag].
	sidebarWidth int

	// sidebarUserSized records that the user has dragged the splitter, which switches the sidebar
	// from auto-fit to the explicit width they chose. VS Code behaves the same way: it never
	// second-guesses a sash you dragged. Without this flag the auto-fit would silently undo every
	// drag on the next expand/collapse, which reads as the splitter not working at all.
	sidebarUserSized bool

	clipBuf      string
	statusMsg    string
	statusUntil  time.Time
	dragMode     string // "editor" while a drag-select is active.
	lastClick    clickRecord
	lastTabRects []tabRect

	// lastShiftAt is the wall-clock time we last saw any mouse event
	// carrying the Shift modifier. Some terminals (notably Zellij over
	// macOS Terminal) report modifier state in a separate ButtonNone
	// event right before the wheel event, instead of folding the
	// modifier into the wheel event itself. We treat a wheel event as
	// shifted when one of those modifier-state events arrived within
	// modifierStickyWindow. See handleMouse.
	lastShiftAt time.Time

	menuOpen       bool
	hoveredMenuRow int       // index into menuItems of the row under the mouse, or -1.
	lastEscape     time.Time // timestamp of the previous Esc press, for double-tap detection.

	// menuScroll is how many rows the action menu is scrolled by. Used
	// identically by the renderer and by BOTH hit-tests, so a click always
	// lands on the row the user can actually see.
	menuScroll int

	// Prompt modal — single-line text input with OK / Cancel. Used by
	// Rename and New File. See modals.go for render + event handling.
	promptOpen     bool
	promptTitle    string
	promptHint     string
	promptValue    []rune
	promptCursor   int
	promptScroll   int
	promptCallback func(*App, string)

	// Confirm modal — Yes / No, used by Delete. confirmHover is 0 for No
	// (the safe default) or 1 for Yes.
	confirmOpen     bool
	confirmTitle    string
	confirmMessage  string
	confirmHover    int
	confirmCallback func(*App)

	// confirmInfo flips the confirm modal into a single-button "OK"
	// flavour used for reporting things back to the user — like the
	// full stderr from a failed custom action — that don't need a
	// Yes/No decision. confirmMessageLines, when non-nil, supersedes
	// confirmMessage so the renderer can draw a multi-line body for
	// scp / ssh diagnostics that naturally wrap.
	confirmInfo         bool
	confirmMessageLines []string
	confirmInfoScroll   int

	// Save/Discard/Cancel modal — used when closing a dirty tab or
	// quitting with unsaved changes. dirtyHover indexes the button row:
	// 0 = Cancel (safe default for an accidental Enter), 1 = Discard,
	// 2 = Save. Save and Discard run the corresponding callbacks; Cancel
	// just dismisses.
	dirtyOpen            bool
	dirtyTitle           string
	dirtyMessage         string
	dirtyHover           int
	dirtySaveCallback    func(*App)
	dirtyDiscardCallback func(*App)

	// Form modal — multi-field input collected before a custom action's
	// shell command runs. See formmodal.go for layout, focus traversal,
	// and the env-var injection that turns submitted values into KEY=
	// pairs the spawned shell can read. Mutually exclusive with every
	// other modal, like prompt/confirm.
	formOpen     bool
	formTitle    string
	formPrompts  []customactions.Prompt
	formValues   map[string]string // canonical store keyed by Prompt.Key
	formText     [][]rune          // per-prompt rune slice (text rows only; nil for selects)
	formCursor   []int             // caret position into formText[i]; index for selects
	formScroll   []int             // horizontal scroll offset for text rows
	formFocus    int               // which prompt row owns the keyboard
	formCallback func(*App, map[string]string)

	// Right-click context menu over the file tree.
	contextOpen  bool
	contextX     int
	contextY     int
	contextNode  *filetree.Node
	contextItems []contextItem
	contextHover int

	// Find bar — opened with Esc-f or the "Find in file" menu entry. The
	// bar is a strip pinned above the status bar; while it's open it owns
	// the keyboard. The active tab carries the query and match list (see
	// editor.Tab.SetFindQuery), so each tab remembers its own search
	// across closes / reopens.
	findOpen   bool
	findValue  []rune
	findCursor int
	findScroll int

	// Replace row. findReplaceOpen adds a second row to the bar and is
	// sticky across closes, the way VS Code remembers the expanded state.
	// findFocus decides which of the two inputs the editing keys and the
	// caret belong to — see findFocusedField.
	findReplaceOpen bool
	findFocus       findField
	replaceValue    []rune
	replaceCursor   int
	replaceScroll   int

	// Auto-scroll while drag-selecting past the editor's top/bottom edge.
	// lastDragX/Y is the most recent mouse position so the auto-scroll
	// tick can extend the selection at the user's column even though the
	// mouse hasn't moved.
	autoScrollStop chan struct{}
	autoScrollDir  int // -1 up, 0 idle, +1 down
	lastDragX      int
	lastDragY      int

	// treeRefreshStop signals the background tree-refresh goroutine to exit.
	treeRefreshStop chan struct{}
	// refresh is the bookkeeping for the background git half of the 10s refresh (refresh.go).
	refresh refreshState

	// gitBranch is the current branch name for the project root (or a
	// short commit SHA when HEAD is detached). Empty when the root isn't
	// a git repo. Updated on the same 10-second tick as refreshGitStatus.
	gitBranch string

	// customActions is the list of user-configured shell-out actions
	// loaded from ~/.config/spiceedit/actions.json at startup. When
	// non-empty they prepend a new group to the action menu — see
	// menuLayout. nil / empty when the user hasn't configured any.
	customActions []customactions.Action

	// finder + finder modal state — project-wide file search ("Esc p"
	// or ≡ → Find file). The Finder owns the cached index and a
	// background-build goroutine; the rest of these fields are
	// transient UI state for the modal itself.
	finder *finder.Finder
	// Command palette — Esc k. Fuzzy search over every action in menuLayout(),
	// scored with internal/finder so "fuzzy" means one thing in this editor.
	paletteOpen     bool
	paletteQuery    []rune
	paletteCursor   int
	paletteSelected int
	paletteScroll   int
	paletteResults  []paletteResult
	// A non-nil override makes the palette a general picker (outline, fixes).
	paletteOverride []paletteCommand
	paletteTitle    string

	// LSP completion popup — Esc SPACE, or automatically while typing. See
	// completion.go for the contract that keeps it from eating keystrokes.
	completionOpen     bool
	completionAuto     bool                 // opened by typing: Enter is NOT consumed
	completionAll      []lsp.CompletionItem // the server's answer, re-filtered as you type
	completionItems    []lsp.CompletionItem
	completionSelected int
	completionScroll   int
	completionPrefix   string
	// completionGen is bumped on every key event; a debounce timer or answer
	// carrying an older value is dropped.
	completionGen    uint64
	completionCancel context.CancelFunc
	// completionTimer is the armed debounce, kept so shutdown can stop it (lifecycle.go).
	completionTimer *time.Timer
	// life is shutdown bookkeeping: liveness registration and tracked subprocess jobs (lifecycle.go).
	life lifecycle
	// completionAutoOff is config.json's completion.auto=false, inverted so the
	// zero value (and every test App) keeps the default ON.
	completionAutoOff bool
	// completionSource stubs the language server in tests; nil means
	// a.lsp.Completion (completionFetcher).
	completionSource completionFunc
	// inline is AI inline suggestions (ghost text), end to end: settings, the
	// debouncer while ON, the request in flight and the suggestion on screen.
	// The zero value is OFF and constructs nothing. See inlinewire.go.
	inline inlineState

	// Inline git blame — Esc b. Cursor line only, cached per (path, line),
	// computed off the event loop and delivered as a posted event.
	blameEnabled  bool
	blameCache    map[blameKey]string
	blameInflight map[blameKey]bool

	// Document highlight (fork) — ambient tint of every visible occurrence
	// of the identifier under the cursor, no key of its own. Cached against
	// (path, sym, ScrollY, height, lineCount) because draw() repaints on
	// every event including bare mouse motion, and an uncached scan on each
	// of those would be a stall the user reads as the editor hanging. See
	// dochighlight.go.
	docHighlightPath    string
	docHighlightSym     string
	docHighlightScrollY int
	docHighlightHeight  int
	docHighlightVersion uint64

	blame               *blameScheduler // inline-blame debounce + single-flight; see blame.go
	docHighlightMatches []editor.Match

	// Highest open-request sequence already honoured. See consumeOpenRequest.
	lastOpenSeq int64

	// Diff view — Esc o. diffSource is the real file the open synthetic tab is
	// showing, so a second Esc o can flip the baseline instead of stacking tabs.
	diffSource   string
	diffBaseline diffBaseline

	// Bookmarks — Esc m marks, Esc ' cycles. No plugin in herdr's marketplace
	// bookmarks a file:line; the harpoon ports mark panes, not places in code.
	bookmarks     []bookmark
	bookmarkIndex int

	// Breakpoints (fork, Lane B stage 1) — Esc 9 toggles, the Esc 5 debug
	// picker lists. NO debug adapter behind this: an edit-tracking, exportable
	// mark, kept current by syncBreakpoints (see breakpoints.go) from the same
	// polled call site as active/openRequest below. bpStore is nil-safe and
	// swallows its own failures, matching state.Publisher's contract.
	breakpoints []Breakpoint
	bpStore     *state.BreakpointStore

	// Debug adapter (fork, Lane B stage 2) — F5 runs the program under a real
	// debugger and stops it on those breakpoints. debug is nil whenever no
	// session exists, which is what every call site checks and what clears the
	// stopped marker; dapReg is created lazily on the first F5, so a project
	// that never debugs pays nothing. See debug.go.
	debug  *debugSession
	dapReg *dap.Registry

	// launch is the project's .vscode/launch.json plus the configuration the
	// user last picked out of it. See launchpicker.go — the choice is held in
	// MEMORY ONLY and dropped whenever the file changes underneath it.
	launch launchState

	// The Debug PANEL contract (fork, Lane B stage 5). debugPub mirrors the
	// session out to debug-session.json the way active publishes the cursor;
	// lastDebugSeq is the highest debug-request sequence already honoured.
	//
	// 🔴 lastDebugSeq starts at debugRequestFloor, NOT at zero like lastOpenSeq.
	// A stale open-request honoured once at startup reopens a file; a stale
	// debug-request honoured once at startup launches a process nobody asked
	// for. See consumeDebugRequest in debug.go.
	debugPub     *state.DebugPublisher
	lastDebugSeq int64

	// lastDebugOutput survives the session that produced it (fork, Lane B stage
	// 3), so the debug console can be read AFTER the program exits — which is
	// when you most want it. Cleared when the next run starts. See debugview.go.
	lastDebugOutput []string

	finderOpen     bool
	finderQuery    []rune
	finderCursor   int
	finderScroll   int
	finderSelected int
	finderResults  []finder.Result

	// confirmCancelHook runs when the active confirm modal is dismissed
	// without a Yes — i.e. the user picked No, hit Esc, or clicked
	// outside. Set after openConfirm by flows that want to react to the
	// negative answer (today: format-trust deny, format-install
	// decline). closeAllModals clears it so a stale hook can't fire on
	// an unrelated future modal.
	confirmCancelHook func(*App)

	quit bool
}

// New initialises the screen and mouse, builds the file tree at rootDir,
// and returns an App ready to Run.
func New(rootDir string) (*App, error) {
	scr, err := tcell.NewScreen()
	if err != nil {
		return nil, err
	}
	if err := scr.Init(); err != nil {
		return nil, err
	}
	scr.EnableMouse(tcell.MouseButtonEvents | tcell.MouseDragEvents | tcell.MouseMotionEvents)

	th := theme.Default()
	scr.SetStyle(tcell.StyleDefault.Background(th.BG).Foreground(th.Text))
	scr.Clear()

	tree, err := filetree.New(rootDir)
	if err != nil {
		scr.Fini()
		return nil, err
	}

	a := &App{
		screen: scr,
		theme:  th,
		// The TREE's resolved path, not the raw argument. herdr launches a plugin pane with --cwd
		// and no argv, so rootDir arrives as "." — which showed up as a project named "." on the
		// start page, and, worse, was published to active.json as root:"." where every companion
		// panel would resolve it against ITS OWN working directory rather than the editor's.
		rootDir:        tree.Root.Path,
		active:         state.NewPublisher(),
		bpStore:        state.NewBreakpointStore(),
		debugPub:       state.NewDebugPublisher(),
		lastDebugSeq:   debugRequestFloor,
		tree:           tree,
		hoveredMenuRow: -1,
		sidebarShown:   true,
		blameEnabled:   true,
		sidebarWidth:   defaultSidebarWidth,
	}
	a.breakpoints = loadPersistedBreakpoints(a.rootDir)
	a.setActiveFolder(tree.Root.Path)
	a.loadSpiceConfig()
	a.refreshGitStatus()
	a.loadCustomActions()
	a.flash("Welcome — click a file to open · click  ≡  for the menu")
	a.startTreeRefresh()
	// Kick off the project file index in the background so that by
	// the time the user hits Esc-p (or ≡ → Find file) the modal can
	// open with results already in hand. On a 50k-file repo this
	// takes ~150ms; the user pays it once at startup instead of
	// when they're trying to navigate.
	a.finder = finder.New(rootDir)
	scr2 := a.screen
	a.finder.Rebuild(func() {
		_ = scr2.PostEvent(&finderRebuiltEvent{when: time.Now()})
	})
	return a, nil
}

// NewSingleFile is the lean alternative to New for the "spiceedit
// somefile.md" invocation: no file tree, no project finder index,
// no background tree-refresh goroutine, sidebar hidden. The user
// asked for one file — we don't pay the cost of walking and watching
// the surrounding directory tree just to render a file they wanted
// to look at in isolation. The tree-toggle row in the action menu
// is filtered out via the hasTree visibility predicate so the user
// can't accidentally try to show a sidebar that doesn't exist.
//
// rootDir is still recorded (set to the file's parent) so file-level
// actions that need a base directory — Save As, New File, the
// relative/absolute path helpers — have somewhere to anchor.
func NewSingleFile(filePath string) (*App, error) {
	scr, err := tcell.NewScreen()
	if err != nil {
		return nil, err
	}
	if err := scr.Init(); err != nil {
		return nil, err
	}
	scr.EnableMouse(tcell.MouseButtonEvents | tcell.MouseDragEvents | tcell.MouseMotionEvents)

	th := theme.Default()
	scr.SetStyle(tcell.StyleDefault.Background(th.BG).Foreground(th.Text))
	scr.Clear()

	rootDir := filepath.Dir(filePath)
	if rootDir == "" {
		rootDir = "."
	}

	a := &App{
		screen: scr,
		theme:  th,
		// Absolute for the same reason as above; single-file mode has no tree to borrow it from.
		rootDir:        absOr(rootDir),
		active:         state.NewPublisher(),
		bpStore:        state.NewBreakpointStore(),
		debugPub:       state.NewDebugPublisher(),
		lastDebugSeq:   debugRequestFloor,
		tree:           nil,
		hoveredMenuRow: -1,
		sidebarShown:   false,
		sidebarWidth:   defaultSidebarWidth,
	}
	a.breakpoints = loadPersistedBreakpoints(a.rootDir)
	a.setActiveFolder(rootDir)
	a.loadSpiceConfig()
	a.loadCustomActions()
	// openFile loads the file's git gutter markers itself (a file-scoped
	// `git diff`), so single-file mode shows change bars on open without
	// the whole-repo status or tree walk that New performs.
	a.openFile(filePath)
	return a, nil
}

// loadCustomActions reads the user's actions.json (if any) and stores
// the parsed list on the App. Failures are surfaced as a status flash
// so a typo in the config file isn't silently swallowed, but they
// don't block startup — the editor still opens with no custom actions
// in the menu.
func (a *App) loadCustomActions() {
	path := customactions.DefaultPath()
	actions, err := customactions.Load(path)
	if err != nil {
		a.flash("custom actions: " + err.Error())
		return
	}
	a.customActions = actions
}

// loadSpiceConfig reads ~/.config/spiceedit/config.json (if any),
// resolves the Nerd Fonts auto/on/off mode to a concrete bool via
// icons.Resolve, and stamps the result onto the file tree so the
// next render starts drawing glyphs (or doesn't). A malformed
// config flashes a status message but never blocks startup — the
// editor falls back to Defaults() and keeps going.
func (a *App) loadSpiceConfig() {
	cfg, err := spiceconfig.Load(spiceconfig.DefaultPath())
	if err != nil {
		a.flash("config: " + err.Error())
	}
	a.completionAutoOff = !cfg.CompletionAuto
	if a.tree != nil {
		a.tree.IconsEnabled = icons.Resolve(cfg.Icons)
		// Only re-derive when the user turned it OFF: New() already built the set with the filter
		// on, and rebuilding it here would mean a second `git ls-files` on every startup.
		if !cfg.RespectGitignore {
			a.tree.RespectGitignore(false)
			a.refreshTree()
		}
	}
}

// refreshTree calls tree.Refresh when the file tree exists, and is a
// no-op in single-file mode. File operations (create / rename / delete)
// call this after touching the disk so callers don't have to nil-check
// every site. The git-status and finder refreshes that usually
// accompany it already guard themselves internally.
func (a *App) refreshTree() {
	if a.tree == nil {
		return
	}
	a.tree.Refresh()
}

// refreshGitStatus re-runs `git status --porcelain` against the project
// root and stamps the resulting dirty-paths sets onto the file tree, so
// changed files render in the Modified color on the next draw. It's
// cheap (a couple of forks) but not free — we only call it from the
// 10-second tree-refresh tick and right after our own file operations,
// not on every keystroke. A non-git project leaves the tree's dirty
// maps empty, which the renderer treats as "everything clean".
func (a *App) refreshGitStatus() {
	if a.tree == nil {
		// Single-file mode has no tree to stamp dirty-path sets onto,
		// but the open tab can still show per-line gutter markers —
		// those come from a single `git diff` on the file itself and
		// don't need the (deliberately skipped) directory walk. Skip
		// the whole-repo `git status` and just refresh the gutter.
		a.refreshGitLineChanges()
		return
	}
	st := loadGitStatus(a.rootDir)
	if !st.IsRepo {
		a.tree.DirtyFiles = nil
		a.tree.DirtyFolders = nil
		a.gitBranch = ""
		a.refreshGitLineChanges()
		return
	}
	dirtyFiles := rebaseGitPaths(st.DirtyFiles, a.tree.Root.Path)
	a.tree.DirtyFiles = dirtyFiles
	a.tree.DirtyFolders = dirtyFolderSet(dirtyFiles, a.tree.Root.Path)
	a.gitBranch = st.Branch
	a.refreshGitLineChanges()
}

// refreshGitLineChanges refreshes git state for every open text tab. The
// repo-wide unmerged set is identical for every tab, so it is computed once
// here and handed to each, not re-run per tab.
func (a *App) refreshGitLineChanges() {
	var unmerged map[string]bool
	computed := false
	for _, tab := range a.tabs {
		if !tabHasGitState(tab) {
			continue
		}
		if !computed {
			unmerged, computed = gitUnmergedPaths(a.rootDir), true
		}
		a.refreshTabGitStateWith(tab, unmerged)
	}
}

// refreshTabGitState re-reads everything this tab knows about git: the
// line-level change bars, and whether git considers the file unmerged (which
// is what authorises the conflict scan).
//
// 🔴 One function, called from every site that used to assign GitLines by
// hand. There were three of them, and two facts about the same tab kept in
// step by three separate call sites is two facts that will eventually
// disagree: the gutter would say "modified" while the conflict overlay said
// "clean", or vice versa, and nothing on screen would explain which was right.
//
// Deliberately not called for image or synthetic tabs — neither has a path git
// has an opinion about.
//
// The unmerged set is repo-wide, so loops over many tabs (and the background
// refresh) compute it once and call refreshTabGitStateWith / installTabGitState
// instead of paying for it per tab. installTabGitState is still the ONE place
// that assigns the two facts.
func (a *App) refreshTabGitState(t *editor.Tab) {
	if !tabHasGitState(t) {
		return
	}
	a.refreshTabGitStateWith(t, gitUnmergedPaths(a.rootDir))
}

// refreshTabGitStateWith is refreshTabGitState for a caller that already holds
// the repo's unmerged set: it loads this tab's line changes and installs both.
func (a *App) refreshTabGitStateWith(t *editor.Tab, unmerged map[string]bool) {
	if !tabHasGitState(t) {
		return
	}
	a.installTabGitState(t, loadGitLineChanges(a.rootDir, t.Path), unmerged)
}

// tabHasGitState reports whether git has an opinion about this tab at all.
func tabHasGitState(t *editor.Tab) bool {
	return t != nil && t.Path != "" && !t.IsImage() && !t.Synthetic
}

// installTabGitState is the single assignment site for a tab's git facts: the
// line change bars and the unmerged flag, kept in step, then the conflict rescan.
// Both the synchronous callers and the background refresh's apply end here.
func (a *App) installTabGitState(t *editor.Tab, lines map[int]editor.GitLineChange, unmerged map[string]bool) {
	t.GitLines = lines
	// 🔴 git is the authority on WHETHER; the scanner only says WHERE. Without
	// this line any file containing a well-formed marker sequence — a test
	// fixture, a merge-tool README, this editor's own conflict_test.go — would
	// light up as conflicted in a perfectly clean checkout.
	t.GitUnmerged = unmerged[t.Path]
	t.RescanConflicts()
}

// startTreeRefresh launches a goroutine that posts a treeRefreshEvent every
// treeRefreshInterval. The main event loop reacts by calling tree.Refresh,
// which keeps the sidebar in sync with on-disk changes from outside the
// editor (git, mv, another tmux pane, etc.).
func (a *App) startTreeRefresh() {
	a.treeRefreshStop = make(chan struct{})
	stop := a.treeRefreshStop
	scr := a.screen
	go func() {
		ticker := time.NewTicker(treeRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case t := <-ticker.C:
				_ = scr.PostEvent(&treeRefreshEvent{when: t})
			}
		}
	}()
}

// stopTreeRefresh signals the background tree-refresh goroutine to exit.
// Safe to call multiple times.
func (a *App) stopTreeRefresh() {
	if a.treeRefreshStop != nil {
		close(a.treeRefreshStop)
		a.treeRefreshStop = nil
	}
}

// Close releases the terminal back to the user. Always call this before exit.
func (a *App) Close() {
	a.shutdownBackground()
	if a.lsp != nil {
		a.lsp.Stop() // idempotent; covers a Run that never reached its own exit path
	}
	if a.screen != nil {
		a.screen.Fini()
	}
}

// Run is the editor's main event loop. It blocks on PollEvent, dispatches
// each event, redraws, and exits when a.quit is set.
func (a *App) Run() error {
	a.width, a.height = a.screen.Size()
	a.beginLifecycle()
	a.startRequestWatch()
	a.startLSP()
	if a.lsp != nil {
		a.lspAvailable = len(a.lsp.Available()) > 0
	}
	if tab := a.activeTabPtr(); tab != nil {
		a.lspDidOpen(tab.Path, tab.Buffer.String())
	}
	a.draw()
	a.screen.Show()

	for !a.quit {
		ev := a.screen.PollEvent()
		if ev == nil {
			break
		}
		a.step(ev)
	}
	a.active.Flush() // do not lose the final position inside the debounce window
	// 🔴 The CLEAN-EXIT half of the staleness contract, and it belongs in this
	// block rather than beside stopDebugSession below: a panel that outlives the
	// editor must find "idle", not the last thing that was true. The other half
	// (a SIGKILLed editor, which never reaches here at all) is the reader's
	// timestamp check — see internal/state/debugsession.go.
	a.publishDebugIdle()
	if a.bpStore != nil {
		a.bpStore.Flush() // do not lose a breakpoint toggled just before quitting
	}
	// A debugged process must never outlive the editor that launched it — the
	// adapter does not advertise a terminate request, so this is what actually
	// kills it. See debug.go / dap.Client.Disconnect.
	a.stopDebugSession()
	a.shutdownBackground() // withdraw from the liveness registry before the slower LSP stop
	if a.lsp != nil {
		a.lsp.Stop()
	}
	return nil
}

// step handles one event and flushes the resulting frame.
func (a *App) step(ev tcell.Event) {
	a.handleEvent(ev)
	a.consumeOpenRequest()
	a.consumeDebugRequest()
	a.draw()
	// syncBreakpoints runs BEFORE publishDebug: the panel's breakpoint list
	// comes out of a.breakpoints, and publishing first would mirror a set
	// that is one event behind the marks the user can see in the gutter.
	a.syncBreakpoints()
	a.publishActive()
	a.publishDebug()
	a.maybeSyncLSP()
	a.screen.Show()
}

// publishActive tells internal/state where the cursor is. Called once per event from Run rather
// than from each of the ~40 places that move the cursor or switch tabs: a single call site cannot
// miss a case, and Publisher.Set is a couple of comparisons when nothing changed.
func (a *App) publishActive() {
	if tab := a.activeTabPtr(); tab != nil {
		a.active.Set(tab.Path, tab.Cursor.Line, tab.Cursor.Col, a.rootDir)
		return
	}
	a.active.Set("", 0, 0, a.rootDir)
}

// consumeOpenRequest honours a pending "open this file at this line" request
// from a panel. Polled from the SAME single call site as publishActive, and for
// the same reason: one site cannot miss a case.
//
// This is the direction that turns reading into editing. active.json tells the
// panels where the cursor is; this brings a location back the other way, so the
// Review panel can hand you a `path:line` from the agent's diff and you land on
// it in a real editor with a language server attached — rather than reading the
// diff in one pane and hunting for the line in another.
//
// The sequence number is the whole guard. Without it the editor either reopens
// the same file on every tick or ignores every request after the first; with it
// a request is honoured exactly once, and a stale file left on disk from an
// earlier session can never yank the user somewhere they did not ask to go.
func (a *App) consumeOpenRequest() {
	req, ok := state.ReadOpenRequest()
	if !ok || req.Seq <= a.lastOpenSeq {
		return
	}
	a.lastOpenSeq = req.Seq
	if _, err := os.Stat(req.File); err != nil {
		a.flash("Cannot open " + filepath.Base(req.File))
		return
	}
	// open-request.json is one global file shared by every running editor, so
	// with two editors open on different projects a single panel-issued jump
	// would otherwise land in BOTH of them. Recording lastOpenSeq above before
	// this check is what makes a request outside our project consumed rather
	// than retried forever — only the editor whose rootDir actually contains
	// the file opens it. debug-request.json shares the rule and the helper.
	if !a.withinRoot(req.File) {
		return
	}
	a.openFile(req.File)
	tab := a.activeTabPtr()
	if tab == nil {
		return
	}
	// The wire is 1-based because that is how every tool prints a location and
	// how a human reads one; the buffer is 0-based.
	line, col := req.Line-1, req.Col-1
	if line < 0 {
		line = 0
	}
	if col < 0 {
		col = 0
	}
	tab.MoveCursorTo(editor.Position{Line: line, Col: col}, false)
}

// handleEvent routes a tcell event to its specific handler.
func (a *App) handleEvent(ev tcell.Event) {
	switch e := ev.(type) {
	case *tcell.EventResize:
		a.width, a.height = a.screen.Size()
		a.screen.Sync()
	case *tcell.EventKey:
		a.handleKey(e)
	case *tcell.EventMouse:
		a.handleMouse(e)
	case *autoScrollEvent:
		a.handleAutoScroll()
	case *treeRefreshEvent:
		a.refreshTreeNow()
		// The registry heartbeat rides the same 10s tick: an entry whose beat
		// is older than state.EditorStaleAfter stops counting as a live editor.
		_ = beatEditor()
	case *lspHoverEvent:
		a.handleLSPHover(e)
	case *lspJumpEvent:
		a.handleLSPJump(e)
	case *diagnosticsEvent:
		a.handleDiagnostics(e)
	case *debugEvent:
		a.handleDAPEvent(e)
	case *debugStartedEvent:
		a.handleDebugStarted(e)
	case *debugStoppedEvent:
		a.handleDebugStopped(e)
	case *debugRebindEvent:
		a.handleDebugRebind(e)
	case *debugEvalEvent:
		a.handleDebugEval(e)
	case *debugLogEvent:
		a.flash(e.msg)
	case *debugVarsEvent:
		a.handleDebugVars(e)
	case *debugThreadsEvent:
		a.handleDebugThreads(e)
	case *completionEvent:
		a.handleCompletion(e)
	case *completionTimerEvent:
		a.handleCompletionTimer(e)
	case *referencesEvent:
		a.handleReferences(e)
	case *symbolsEvent:
		a.handleSymbols(e)
	case *workspaceSymbolsEvent:
		a.handleWorkspaceSymbols(e)
	case *codeActionsEvent:
		a.handleCodeActions(e)
	case *renameEvent:
		a.handleRename(e)
	case *blameEvent:
		a.handleBlame(e)
	case *lspLogEvent:
		a.flash(e.msg)
	case *customActionDoneEvent:
		a.handleCustomActionDone(e)
	case *formatDoneEvent:
		a.handleFormatDone(e)
	case *finderRebuiltEvent:
		// The background indexer just finished. Re-run the visible
		// query so "Indexing…" gives way to real results without
		// the user having to type or wait for the next keystroke.
		if a.finderOpen {
			a.refreshFinderResults()
		}
	case *searchResultsEvent:
		a.handleSearchResults(e)
	case selfApplyingEvent:
		e.apply(a)
	}
}

// selfApplyingEvent is a posted event that knows how to apply itself to the
// App on the main loop. New background-work events implement it in their own
// file instead of adding another case above, so parallel features do not all
// edit this one switch. apply runs on the UI goroutine, like every case here.
type selfApplyingEvent interface {
	tcell.Event
	apply(a *App)
}

// refreshTreeNow re-runs the same refresh pipeline the 10s timer
// fires: rescan the file tree (preserving expansion state), reconcile
// any open tabs with disk, then refresh git status, per-tab git state
// and the finder index. Called from the periodic event and from
// runCustomAction's success path so a Copy-from-remote action's output
// is visible immediately instead of after the next tick.
//
// Only the cheap local half (directory reload, mtime stats) runs here on
// the UI goroutine. Everything that forks git runs in the background and
// lands as one event (see refresh.go), so a slow repo cannot freeze input.
func (a *App) refreshTreeNow() {
	if a.tree != nil {
		a.tree.ReloadDirs()
	}
	a.reconcileOpenTabsWithDisk()
	a.startGitRefresh()
}

// handleCustomActionDone surfaces the result of an async custom-action
// run. Success flashes a brief confirmation and forces a sidebar
// refresh so a freshly-pulled file appears in the file tree without
// waiting for the 10-second auto-refresh tick. Failure opens an info
// modal with the captured stderr — the prior 1-line flash truncated
// scp's actual diagnostics, which is exactly the case where the user
// most needs to read them.
func (a *App) handleCustomActionDone(e *customActionDoneEvent) {
	if e.err != nil {
		title := "Action failed: " + e.label
		body := splitErrorOutput(e.err, e.output)
		a.openInfo(title, body)
		return
	}
	a.flash(e.label + " — done")
	a.refreshTreeNow()
}

// splitErrorOutput formats the action's captured output for the info
// modal: an opening line summarising the exit error, then up to a
// handful of lines of trimmed stderr, with the actions.log path as
// the closing line so the user knows where to find the full record.
// Pulled out so handleCustomActionDone reads as the routing decision
// it really is.
func splitErrorOutput(runErr error, out []byte) []string {
	const maxLines = 8
	const maxLineWidth = 78

	body := []string{strings.TrimSpace(runErr.Error())}
	captured := strings.TrimRight(string(out), "\n")
	if captured != "" {
		body = append(body, "")
		count := 0
		for _, ln := range strings.Split(captured, "\n") {
			ln = strings.TrimRight(ln, "\r")
			if runeLen(ln) > maxLineWidth {
				ln = string([]rune(ln)[:maxLineWidth-1]) + "…"
			}
			body = append(body, ln)
			count++
			if count >= maxLines {
				body = append(body, "… (truncated; see actions.log)")
				break
			}
		}
	}
	if logPath := customactions.LogPath(); logPath != "" {
		body = append(body, "", "Full output: "+logPath)
	}
	return body
}

// reconcileOpenTabsWithDisk runs once per background tick. For every
// open tab with a real path it stats the file, compares the on-disk
// mtime to what the tab last knew, and reacts:
//
//   - File missing  → flash once, mark the tab dirty so the user knows.
//   - Disk newer, tab clean → reload the buffer silently, flash success.
//   - Disk newer, tab dirty → leave the buffer alone, flash a warning
//     that saving will overwrite.
//
// Untitled tabs (Path == "") are skipped because there's no disk file to
// reconcile against.
func (a *App) reconcileOpenTabsWithDisk() {
	for _, tab := range a.tabs {
		if tab.Path == "" {
			continue
		}
		info, err := os.Stat(tab.Path)
		if os.IsNotExist(err) {
			if !tab.DiskGone {
				tab.DiskGone = true
				tab.Dirty = true
				a.flash(fmt.Sprintf("%s deleted on disk", filepath.Base(tab.Path)))
			}
			continue
		}
		if err != nil {
			// Permission denied or some other transient stat error — leave
			// the tab as-is rather than spamming the user with a flash.
			continue
		}
		if tab.DiskGone {
			// File reappeared. Force the mtime check below to fire so we
			// either reload or warn about a dirty conflict.
			tab.DiskGone = false
			tab.Mtime = time.Time{}
		}
		if !info.ModTime().After(tab.Mtime) {
			continue // unchanged on disk.
		}
		if tab.Dirty {
			a.flash(fmt.Sprintf("%s changed on disk — your edits will overwrite on save",
				filepath.Base(tab.Path)))
			// Update Mtime so we don't re-flash every tick for the same change.
			tab.Mtime = info.ModTime()
			continue
		}
		if err := tab.Reload(); err != nil {
			a.flash(fmt.Sprintf("%s reload failed: %v", filepath.Base(tab.Path), err))
			continue
		}
		a.flash(fmt.Sprintf("%s reloaded from disk", filepath.Base(tab.Path)))
	}
}

// -----------------------------------------------------------------------------
// Layout helpers
// -----------------------------------------------------------------------------

// sidebarW is the effective width of the sidebar block (file tree +
// splitter): zero when hidden, a.sidebarWidth otherwise. Every layout
// helper and click router goes through this so toggling/resizing the
// panel reshapes the entire UI in one place.
func (a *App) sidebarW() int {
	if !a.sidebarVisible() {
		return 0
	}
	w := a.sidebarWidth
	if !a.sidebarUserSized {
		w = a.autoSidebarWidth()
	}
	if max := a.maxSidebarWidth(); w > max {
		w = max
	}
	if w < minSidebarWidth {
		w = minSidebarWidth
	}
	return w
}

// autoSidebarWidth is the width the file tree wants in order to show its names: the tree reports
// what most of its expanded rows need (autoSidebarPercentile, not the longest -- one deep filename
// must not size the whole panel), bounded by a fraction of the pane so a nested project cannot push
// the editor out.
//
// This is what makes the sidebar grow as well as shrink. It only ever narrowed before -- clamped
// down from a fixed 30-column preference -- so a 145-column pane still clipped ".pending-shots/"
// with 80 columns going spare, and widening the pane changed nothing on the left. The +1 is the
// splitter column, which sidebarRect subtracts back off before drawing.
//
// Never returns less than defaultSidebarWidth, so a project with only short names keeps a normal
// sidebar rather than collapsing to a sliver.
func (a *App) autoSidebarWidth() int {
	want := defaultSidebarWidth
	if a.tree != nil {
		if n := a.tree.FitWidth(autoSidebarPercentile) + 1; n > want {
			want = n
		}
	}
	if cap := a.width * maxAutoSidebarNum / maxAutoSidebarDen; want > cap {
		want = cap
	}
	return want
}

// maxSidebarWidth is the widest the file-explorer block may be at the current pane width: the
// editor keeps minEditorAfterDrag columns whenever there is room for them, and on a pane too narrow
// to afford that the tree pins to its own minimum and the editor takes whatever is left.
//
// Deliberately shared by the auto-narrow in sidebarW and the splitter drag in resizeSidebar. When
// they were separate, a 60-column pane drew a 30-column tree that the very first drag snapped to
// 20 — the splitter appeared to move the wrong way. Sharing the clamp makes what is on screen
// exactly what a drag can reproduce, by construction rather than by keeping two numbers in step.
//
// Monotonic in a.width, which is what keeps a resize from stepping the tree backwards: the result
// is max(minSidebarWidth, width-minEditorAfterDrag), and both terms only grow with width.
func (a *App) maxSidebarWidth() int {
	max := a.width - minEditorAfterDrag
	if max < minSidebarWidth {
		max = minSidebarWidth
	}
	return max
}

// sidebarVisible reports whether the file tree is actually on screen: the user has to want it AND
// the window has to be wide enough to afford it. Keeping the auto-hide separate from the
// sidebarShown preference means a narrow pane borrows the tree's columns without forgetting that
// the user asked for a tree — widen the pane and it reappears with no keypress.
//
// The threshold is treeNeeds, not the tree's preferred width: between the two the tree narrows
// (sidebarW) instead of disappearing.
func (a *App) sidebarVisible() bool {
	return a.sidebarShown && a.tree != nil && a.width >= treeNeeds
}

// sidebarRect returns the file tree's render rectangle (one column
// narrower than the sidebar block — the rightmost column belongs to the
// resize splitter). Zero width when the sidebar is hidden.
func (a *App) sidebarRect() (x, y, w, h int) {
	sw := a.sidebarW()
	if sw <= 0 {
		return 0, 0, 0, 0
	}
	return 0, 0, sw - 1, a.height - 1
}

// splitterX returns the x coordinate of the resize splitter column, or -1
// when the sidebar is hidden (no splitter to draw or click).
//
// Derived from sidebarW, not a.sidebarWidth: on a narrow pane the tree is drawn narrower than the
// stored preference, and reading the preference here would draw the splitter — and hit-test drags
// and hovers — one to twelve columns away from the divider the user can actually see.
func (a *App) splitterX() int {
	sw := a.sidebarW()
	if sw <= 0 {
		return -1
	}
	return sw - 1
}

// resizeSidebar applies the user's desired sidebar width while clamping it
// to a sensible range — the file tree stays wide enough to read names and
// the editor keeps at least minEditorAfterDrag columns. Tiny windows that
// can't satisfy both fall back to the minimum and let the editor shrink.
//
// The upper bound comes from maxSidebarWidth, the same helper the auto-narrow uses, so a drag can
// always reproduce exactly what is on screen.
func (a *App) resizeSidebar(target int) {
	// A drag is an explicit choice, so it pins the width and turns auto-fit off for good.
	a.sidebarUserSized = true
	if target < minSidebarWidth {
		target = minSidebarWidth
	}
	if max := a.maxSidebarWidth(); target > max {
		target = max
	}
	a.sidebarWidth = target
}

// tabBarRect returns the tab bar's screen rectangle (one row tall).
func (a *App) tabBarRect() (x, y, w, h int) {
	sw := a.sidebarW()
	return sw, 0, a.width - sw, 1
}

// editorRect returns the editor body's screen rectangle (everything to the
// right of the sidebar, between the tab bar and the status bar). When the
// find bar is open its rows are taken out of the bottom — the bar is
// pinned directly above the status bar, and is one row taller when the
// replace field is expanded.
func (a *App) editorRect() (x, y, w, h int) {
	sw := a.sidebarW()
	h = a.height - 2
	if a.findOpen {
		h -= a.findBarH()
	}
	return sw, 1, a.width - sw, h
}

// statusRect returns the status bar's screen rectangle (full-width bottom row).
func (a *App) statusRect() (x, y, w, h int) {
	return 0, a.height - 1, a.width, 1
}

// editorSize returns just the (width, height) of the editor body. Used by
// keyboard handlers that need to compute page-up / page-down deltas.
func (a *App) editorSize() (int, int) {
	_, _, w, h := a.editorRect()
	return w, h
}

// menuButtonRect returns the on-screen rectangle of the ≡ icon in the tab
// bar. Click hit-tests in tabBarClick consult this directly. When the
// sidebar is hidden the icon shifts left to fill the corner.
func (a *App) menuButtonRect() (x, y, w, h int) {
	return a.sidebarW(), 0, menuButtonWidth, 1
}

// menuModalRect returns the on-screen rectangle of the action modal,
// centered in the window. Height is derived from the current layout
// so adding custom actions grows the modal automatically.
// menuModalRect is the action menu's rectangle, CLAMPED to the screen.
//
// 🔴 It used to take menuLayout's natural height unclamped, which was fine while
// the menu was short and silently broken once it was not: at 33 rows the modal
// wanted 43 lines and simply drew past the bottom of a 40-row pane, taking the
// last rows — Quit among them — off screen with no indication. The menu is this
// editor's PRIMARY surface (macOS Terminal + tmux frequently swallows
// right-click), so it has to work at the pane heights this project targets: a
// 60-column split beside an agent, not a full-screen terminal.
//
// Overflow is handled by menuScroll rather than by hiding rows, because every
// action is required to stay reachable here.
// scrollMenu moves the action menu by delta rows, clamped so it can never
// scroll past its own content in either direction.
func (a *App) scrollMenu(delta int) {
	_, _, natural := a.menuLayout()
	_, _, _, mh := a.menuModalRect()
	maxScroll := natural - mh
	if maxScroll < 0 {
		maxScroll = 0
	}
	a.menuScroll += delta
	if a.menuScroll > maxScroll {
		a.menuScroll = maxScroll
	}
	if a.menuScroll < 0 {
		a.menuScroll = 0
	}
}

// menuModalRect centers the action menu and limits its height to leave room for scrolling.
func (a *App) menuModalRect() (x, y, w, h int) {
	w = modalWidth
	_, _, h = a.menuLayout()
	if max := a.height - 2; h > max && max > 4 {
		h = max
	}
	x = (a.width - w) / 2
	y = (a.height - h) / 2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	return
}

// -----------------------------------------------------------------------------
// Keyboard
// -----------------------------------------------------------------------------

// handleKey responds to keyboard events. There are intentionally no Ctrl-
// based shortcuts: every action lives behind the ≡ menu so the editor never
// fights the terminal (Ctrl-S/Q flow control) or a tmux/zellij prefix. The
// only "command" key is Esc, which closes the menu and acts as the leader
// for the hotkey table in leader.go (Esc s = Save, Esc u = Undo, etc.).
func (a *App) handleKey(ev *tcell.EventKey) {
	// Every key invalidates any pending automatic completion: a debounce timer
	// or server answer from before this key describes text that has changed.
	a.completionGen++
	// A visible inline suggestion sees every key first. Tab accepts it; any
	// other key — Esc, the leader, included — dismisses it and carries on
	// below as if it had never been there (inlinewire.go).
	if a.inlineKey(ev) {
		return
	}

	// Secondary modals own the keyboard while they're up. Each handler
	// understands Esc (cancel), Enter (submit / activate), and the keys
	// relevant to its layout (text editing for the prompt, arrow keys for
	// the context menu, etc.).
	if a.promptOpen {
		a.handlePromptKey(ev)
		return
	}
	if a.confirmOpen {
		a.handleConfirmKey(ev)
		return
	}
	if a.dirtyOpen {
		a.handleDirtyKey(ev)
		return
	}
	if a.formOpen {
		a.handleFormKey(ev)
		return
	}
	if a.contextOpen {
		a.handleContextKey(ev)
		return
	}
	if a.findOpen {
		a.handleFindKey(ev)
		return
	}
	if a.paletteOpen {
		a.handlePaletteKey(ev)
		return
	}
	// The completion popup consumes only the keys it owns; anything else
	// dismisses it and falls through, so a keystroke is never swallowed.
	if a.completionOpen && a.handleCompletionKey(ev) {
		return
	}
	if a.finderOpen {
		a.handleFinderKey(ev)
		return
	}

	// F8 / Shift+F8 — the VS Code muscle memory for next/prev problem. A
	// bonus path only: Esc . / Esc , (leader.go) and the command palette
	// fully cover this feature on their own. Placed here, after every modal
	// guard above, so an open prompt/confirm/form/etc. still owns the
	// keyboard; and it isn't KeyRune, so it can never be swallowed by the
	// Esc-leader dispatch below.
	if ev.Key() == tcell.KeyF8 {
		if ev.Modifiers()&tcell.ModShift != 0 {
			a.menuPrevProblem()
		} else {
			a.menuNextProblem()
		}
		return
	}

	// Debug keys (fork, Lane B stages 2 and 3), same placement and for the same
	// reasons as F8 above: after every modal guard, so an open prompt still
	// owns the keyboard, and before the Esc block, since an F-key is not
	// KeyRune and could never reach the leader table anyway.
	//
	// All UNSHIFTED. A shifted F-key needs modifyOtherKeys or a kf17-style
	// terminfo entry and is unreliable through tmux/zellij, so nothing is
	// allowed to depend on one. Nothing depends on F-keys arriving at all
	// either: Esc 9 / Esc 5 (leader.go) and the ≡ menu reach every one of
	// these, which is the guaranteed path on a terminal that eats them.
	switch ev.Key() {
	case tcell.KeyF5:
		a.menuDebugStartOrContinue()
		return
	case tcell.KeyF6:
		a.menuDebugPause()
		return
	case tcell.KeyF9:
		a.menuToggleBreakpoint()
		return
	case tcell.KeyF10:
		a.menuDebugStepOver()
		return
	case tcell.KeyF11:
		a.menuDebugStepIn()
		return
	case tcell.KeyF12:
		a.menuDebugStepOut()
		return
	}

	if ev.Key() == tcell.KeyEsc {
		// Esc is the editor's only command key. Behavior:
		//   • menu open  → close it
		//   • menu shut  → open it on the SECOND Esc within doubleEscMs;
		//     a SINGLE Esc arms the leader table (see below).
		// A lone Esc that isn't followed by a leader binding within the
		// window is intentionally a no-op so the key still feels harmless
		// to mash.
		if a.menuOpen {
			a.closeMenu()
			a.lastEscape = time.Time{}
			return
		}
		now := time.Now()
		if !a.lastEscape.IsZero() && now.Sub(a.lastEscape) < doubleEscMs {
			a.openMenu()
			a.lastEscape = time.Time{}
			return
		}
		a.lastEscape = now
		return
	}
	// Esc-leader hotkey: if Esc was pressed within doubleEscMs and this
	// key is bound in the leader table, fire the action and consume the
	// keystroke. Unbound keys fall through to normal handling so a stray
	// Esc doesn't swallow the next character the user types.
	if !a.lastEscape.IsZero() && time.Since(a.lastEscape) < doubleEscMs {
		if ev.Key() == tcell.KeyRune {
			if action := leaderActionFor(ev.Rune()); action != nil {
				a.lastEscape = time.Time{}
				action(a)
				return
			}
		}
	}
	// Any other key cancels a pending Esc so a stale half-tap doesn't
	// surprise the user later.
	a.lastEscape = time.Time{}

	// While the menu is open, only the navigation keys do anything —
	// editing keys are blocked, but Down/Up move the highlight and Enter
	// activates the highlighted row.
	if a.menuOpen {
		if ev.Key() == tcell.KeyRune {
			if action := leaderActionFor(ev.Rune()); action != nil {
				a.lastEscape = time.Time{}
				action(a)
				return
			}
		}
		switch ev.Key() {
		case tcell.KeyDown:
			a.menuMoveSelection(1)
		case tcell.KeyUp:
			a.menuMoveSelection(-1)
		case tcell.KeyEnter:
			a.menuActivate()
		}
		return
	}

	tab := a.activeTabPtr()
	if tab == nil {
		return
	}
	// Image-preview tabs are read-only — no cursor, no editing, no
	// caret movement. Drop every key here so the user can mash arrow
	// keys without anything mysterious happening behind the splash.
	if tab.IsImage() {
		return
	}
	extend := ev.Modifiers()&tcell.ModShift != 0

	switch ev.Key() {
	case tcell.KeyUp:
		tab.MoveCursor(-1, 0, extend)
	case tcell.KeyDown:
		tab.MoveCursor(1, 0, extend)
	case tcell.KeyLeft:
		tab.MoveCursor(0, -1, extend)
	case tcell.KeyRight:
		tab.MoveCursor(0, 1, extend)
	case tcell.KeyHome:
		tab.MoveLineHome(extend)
	case tcell.KeyEnd:
		tab.MoveLineEnd(extend)
	case tcell.KeyPgUp:
		_, h := a.editorSize()
		tab.MoveCursor(-h, 0, extend)
	case tcell.KeyPgDn:
		_, h := a.editorSize()
		tab.MoveCursor(h, 0, extend)
	case tcell.KeyEnter:
		tab.InsertString("\n")
	case tcell.KeyBackspace, tcell.KeyBackspace2:
		tab.Backspace()
	case tcell.KeyDelete:
		tab.Delete()
	case tcell.KeyTab:
		tab.InsertString(tab.IndentUnit)
	case tcell.KeyRune:
		hadSelection := tab.HasSelection()
		tab.InsertRune(ev.Rune())
		a.afterTypedRune(tab, ev.Rune(), hadSelection)
		a.inlineAfterInsert(tab)
	}
}

// -----------------------------------------------------------------------------
// Mouse
// -----------------------------------------------------------------------------

// handleMouse routes a mouse event to whichever panel the cursor is over,
// tracking drag state so a click-drag inside the editor extends the
// selection. When the action menu is open it absorbs all mouse events:
// clicks inside trigger an action, clicks outside dismiss the menu.
func (a *App) handleMouse(ev *tcell.EventMouse) {
	x, y := ev.Position()
	btn := ev.Buttons()

	// Remember when we last saw Shift held down on ANY mouse event.
	// Zellij + macOS Terminal split shift+wheel into two events: a
	// ButtonNone+Shift "modifier state" event, then a WheelDown/Up
	// with no modifier. We bridge them via modifierStickyWindow below.
	if ev.Modifiers()&tcell.ModShift != 0 {
		a.lastShiftAt = time.Now()
	}

	// Secondary modals absorb all mouse input. The order here matches
	// keyboard routing so behavior stays predictable.
	if a.promptOpen {
		a.handlePromptMouse(x, y, btn)
		return
	}
	if a.confirmOpen {
		a.handleConfirmMouse(x, y, btn)
		return
	}
	if a.dirtyOpen {
		a.handleDirtyMouse(x, y, btn)
		return
	}
	if a.formOpen {
		a.handleFormMouse(x, y, btn)
		return
	}
	if a.contextOpen {
		a.handleContextMouse(x, y, btn)
		return
	}
	if a.paletteOpen {
		a.handlePaletteMouse(x, y, btn)
		return
	}
	if a.finderOpen {
		a.handleFinderMouse(x, y, btn)
		return
	}

	if a.menuOpen {
		// The menu can be taller than the pane, so the wheel scrolls it rather
		// than the text underneath — scrolling the buffer behind a modal you are
		// reading is never what was meant.
		if btn&tcell.WheelUp != 0 {
			a.scrollMenu(-2)
			return
		}
		if btn&tcell.WheelDown != 0 {
			a.scrollMenu(2)
			return
		}
		a.updateMenuHover(x, y)
		a.handleMenuMouse(x, y, btn)
		return
	}

	// The find bar is not a modal — the editor stays clickable while it's
	// open — so it only claims a left-click that actually lands on it.
	// Without this the toggles and the Replace buttons would be painted
	// controls that move the text cursor behind them instead of firing.
	// Right-click and wheel events fall through by design.
	if a.handleFindMouse(x, y, btn) {
		return
	}

	// Right-click handling. Over a file-tree row it opens a small context
	// menu with file-management actions for that node; everywhere else
	// it falls through to the main action menu so users have a redundant
	// mouse-only path to it. Note: macOS Terminal + tmux often swallows
	// Button3, which is why every action also lives in the main ≡ menu.
	if btn&tcell.Button3 != 0 {
		if a.tryTreeContextClick(x, y) {
			return
		}
		a.openMenu()
		return
	}

	// Wheel events take priority — they fire even with no button held.
	// Shift+wheel rotates the vertical wheel into horizontal scrolling
	// (the VS Code convention). Most terminals never emit native
	// WheelLeft/WheelRight, so this is the path that actually fires in
	// practice; the dedicated horizontal-wheel branch below is a bonus
	// for terminals that do.
	//
	// We accept "shift was just seen" within modifierStickyWindow as
	// equivalent to shift-on-this-event, because Zellij and friends
	// strip the modifier from the actual wheel event.
	shift := ev.Modifiers()&tcell.ModShift != 0 ||
		(!a.lastShiftAt.IsZero() && time.Since(a.lastShiftAt) < modifierStickyWindow)
	if btn&tcell.WheelUp != 0 {
		if shift {
			a.scrollAtH(x, y, -wheelCols)
		} else {
			a.scrollAt(x, y, -wheelLines)
		}
		return
	}
	if btn&tcell.WheelDown != 0 {
		if shift {
			a.scrollAtH(x, y, wheelCols)
		} else {
			a.scrollAt(x, y, wheelLines)
		}
		return
	}
	if btn&tcell.WheelLeft != 0 {
		a.scrollAtH(x, y, -wheelCols)
		return
	}
	if btn&tcell.WheelRight != 0 {
		a.scrollAtH(x, y, wheelCols)
		return
	}

	leftDown := btn&tcell.Button1 != 0

	// Drag continuation: while we're mid-drag in the editor, every event
	// with the button held extends the selection — even if the cursor has
	// wandered out of the editor pane.
	if leftDown && a.dragMode == "editor" {
		a.editorDrag(x, y)
		return
	}

	// Sidebar resize drag: keep the splitter glued to the mouse x so the
	// panel reshapes live as the user drags.
	if leftDown && a.dragMode == "sidebar" {
		a.resizeSidebar(x + 1)
		return
	}

	// Initial press dispatch.
	if leftDown && a.dragMode == "" {
		sw := a.sidebarW()
		splitX := a.splitterX()
		switch {
		case splitX >= 0 && x == splitX:
			// Double-clicking the sash returns the sidebar to auto-fit, which is what VS Code does
			// with a double-clicked sash. Without this, dragging it once pinned the width for the
			// rest of the session with no way back -- the auto-fit silently stopped following the
			// pane and the only cure was closing and reopening the pane.
			now := time.Now()
			if a.lastClick.x == x && a.lastClick.y == y && now.Sub(a.lastClick.when) < doubleClickMs {
				a.sidebarUserSized = false
				a.lastClick = clickRecord{} // a triple-click must not immediately re-pin
				a.flash("File explorer width: auto")
				return
			}
			a.lastClick = clickRecord{x: x, y: y, when: now}
			a.dragMode = "sidebar"
		case sw > 0 && x < splitX:
			a.sidebarClick(x, y)
		case y == 0:
			a.tabBarClick(x, y)
		case y > 0 && y < a.height-1:
			// With no tab open the editor region is the start page, whose rows are clickable.
			// Only fall through to editorPress when the click missed every row.
			if a.handleStartPageClick(x, y) {
				return
			}
			a.editorPress(x, y)
			a.dragMode = "editor"
		}
		return
	}

	// Button released — exit any drag mode we were in.
	a.dragMode = ""
	a.stopAutoScroll()
}

// handleMenuMouse processes mouse events while the action menu is open.
// Left-click outside the modal closes it; left-click on a row runs that
// row's action (if it is currently enabled).
func (a *App) handleMenuMouse(x, y int, btn tcell.ButtonMask) {
	if btn&tcell.Button1 == 0 {
		return
	}
	mx, my, mw, mh := a.menuModalRect()
	if x < mx || x >= mx+mw || y < my || y >= my+mh {
		a.closeMenu()
		return
	}
	relY := y - my + a.menuScroll
	items, _, _ := a.menuLayout()
	for _, item := range items {
		if item.relY != relY {
			continue
		}
		if item.enabled(a) {
			item.action(a)
		}
		return
	}
}

// scrollAt scrolls whichever panel the (x, y) cursor is over.
func (a *App) scrollAt(x, y, delta int) {
	if sw := a.sidebarW(); sw > 0 && x < sw {
		a.tree.Scroll(delta)
		return
	}
	if y > 0 && y < a.height-1 {
		if t := a.activeTabPtr(); t != nil {
			t.Scroll(delta)
		}
	}
}

// scrollAtH scrolls the panel under (x, y) horizontally by delta cells.
// The file tree has no useful horizontal axis (each row is a single label),
// so we only honor horizontal wheel events when they fall inside the
// editor pane.
func (a *App) scrollAtH(x, y, delta int) {
	if sw := a.sidebarW(); sw > 0 && x < sw {
		return
	}
	if y > 0 && y < a.height-1 {
		if t := a.activeTabPtr(); t != nil {
			t.ScrollH(delta)
		}
	}
}

// tryTreeContextClick opens the right-click context menu when (x, y) lands
// on a tree row. Returns true if it consumed the event so the caller knows
// not to fall back to the main action menu. Right-clicking a node also
// counts as "I'm working here" — the active folder updates so the main
// menu's New File defaults to a sensible target even after the context
// menu closes.
func (a *App) tryTreeContextClick(x, y int) bool {
	sw := a.sidebarW()
	if sw <= 0 {
		return false
	}
	splitX := a.splitterX()
	if x >= splitX {
		return false
	}
	sx, sy, _, _ := a.sidebarRect()
	n, ok := a.tree.HitTest(x-sx, y-sy)
	if !ok {
		return false
	}
	if n.IsDir {
		a.setActiveFolder(n.Path)
	} else {
		a.setActiveFolder(filepath.Dir(n.Path))
	}
	a.openTreeContext(n, x, y)
	return true
}

// sidebarClick toggles a directory or opens a file when the user clicks a
// row in the file tree. Either action also updates the editor's "active
// folder" so the next New File from the main menu defaults to wherever
// the user is currently focused. Clicking the project-root row only
// resets the active folder — it never toggles the root's expansion
// since the root is always shown and there's no useful "collapsed
// root" state.
func (a *App) sidebarClick(x, y int) {
	sx, sy, _, _ := a.sidebarRect()
	n, ok := a.tree.HitTest(x-sx, y-sy)
	if !ok {
		return
	}
	if n == a.tree.Root {
		a.setActiveFolder(a.rootDir)
		return
	}
	if n.IsDir {
		a.setActiveFolder(n.Path)
		a.tree.Toggle(n)
		return
	}
	a.setActiveFolder(filepath.Dir(n.Path))
	a.openFile(n.Path)
}

// setActiveFolder records path as the editor's current working folder and
// mirrors it onto the file tree so the matching row renders with the
// "active" highlight. All writes to a.activeFolder go through here.
func (a *App) setActiveFolder(path string) {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	a.activeFolder = path
	if a.tree != nil {
		a.tree.ActiveFolder = path
	}
}

// tabBarClick dispatches clicks in the tab bar: the leftmost menuButtonWidth
// cells open the action menu; remaining cells switch or close tabs based on
// where the click landed within their rendered geometry.
func (a *App) tabBarClick(x, _ int) {
	sw := a.sidebarW()
	if x >= sw && x < sw+menuButtonWidth {
		a.openMenu()
		return
	}
	for _, r := range a.lastTabRects {
		if x >= r.X && x < r.X+r.Width {
			if x == r.CloseX {
				a.requestCloseTab(r.Index)
				return
			}
			a.activeTab = r.Index
			a.syncActiveTreeFile()
			return
		}
	}
}

// syncActiveTreeFile mirrors the active tab path into the file tree.
func (a *App) syncActiveTreeFile() {
	if a.tree == nil {
		return
	}
	tab := a.activeTabPtr()
	if tab == nil || tab.Path == "" {
		a.tree.ActiveFile = ""
		return
	}
	a.tree.ActiveFile = tab.Path
}

// editorPress handles the initial mouse press inside the editor — placing
// the caret, optionally selecting a word on double-click. Image tabs
// have no caret, so the press is dropped.
func (a *App) editorPress(x, y int) {
	tab := a.activeTabPtr()
	if tab == nil || tab.IsImage() {
		return
	}
	ex, ey, ew, eh := a.editorRect()
	if a.openGitHunkAt(tab, x-ex, y-ey) {
		return
	}
	pos, ok := tab.HitTest(x-ex, y-ey, ew, eh)
	if !ok {
		return
	}

	now := time.Now()
	if a.lastClick.x == x && a.lastClick.y == y && now.Sub(a.lastClick.when) < doubleClickMs {
		a.selectWordAt(tab, pos)
		a.lastClick = clickRecord{} // prevent triple-click from selecting nothing.
		return
	}
	a.lastClick = clickRecord{x: x, y: y, when: now}
	tab.MoveCursorTo(pos, false)
}

// openGitHunkAt opens a diff preview when the user clicks a gutter marker.
func (a *App) openGitHunkAt(tab *editor.Tab, localX, localY int) bool {
	if localX != 0 || localY < 0 {
		return false
	}
	line := tab.ScrollY + localY
	if tab.GitLines[line] == editor.GitLineNone {
		return false
	}
	lines := loadGitHunkPreview(a.rootDir, tab.Path, line)
	if len(lines) == 0 {
		a.openInfo("Git change", []string{"No git diff found for this line."})
		return true
	}
	a.openInfo("Git change · "+filepath.Base(tab.Path), lines)
	return true
}

// editorDrag extends the selection during a click-drag inside the editor.
// (x, y) is clamped to the editor rect so dragging into another pane still
// extends the selection sensibly. When the mouse passes above or below the
// editor we engage auto-scroll so the user can select content that's not
// yet on screen — same feel as VS Code or any GUI text editor. Image tabs
// drop the drag entirely.
func (a *App) editorDrag(x, y int) {
	tab := a.activeTabPtr()
	if tab == nil || tab.IsImage() {
		return
	}
	ex, ey, ew, eh := a.editorRect()

	// Remember where the mouse is so the auto-scroll tick can extend the
	// selection at this column even while the mouse stops moving.
	a.lastDragX = x
	a.lastDragY = y

	// Edge detection: outside the editor's vertical bounds turns on
	// auto-scroll; back inside turns it off.
	switch {
	case y < ey:
		a.startAutoScroll(-1)
	case y >= ey+eh:
		a.startAutoScroll(1)
	default:
		a.stopAutoScroll()
	}

	// Clamp the mouse into the editor and extend the selection there.
	localX := x - ex
	localY := y - ey
	if localX < 0 {
		localX = 0
	}
	if localY < 0 {
		localY = 0
	}
	if localX >= ew {
		localX = ew - 1
	}
	if localY >= eh {
		localY = eh - 1
	}
	pos, ok := tab.HitTest(localX, localY, ew, eh)
	if !ok {
		return
	}
	tab.MoveCursorTo(pos, true)
}

// startAutoScroll begins a timer goroutine that posts autoScrollEvents at
// autoScrollTick intervals so the editor keeps scrolling while the user
// holds the mouse past an edge. dir is -1 (up) or +1 (down). Calling with
// the same direction is a no-op so we don't restart the timer on every
// drag motion event.
func (a *App) startAutoScroll(dir int) {
	if a.autoScrollDir == dir {
		return
	}
	a.stopAutoScroll()
	a.autoScrollDir = dir
	a.autoScrollStop = make(chan struct{})
	stop := a.autoScrollStop
	scr := a.screen
	go func() {
		ticker := time.NewTicker(autoScrollTick)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case t := <-ticker.C:
				_ = scr.PostEvent(&autoScrollEvent{when: t})
			}
		}
	}()
}

// stopAutoScroll signals the auto-scroll goroutine to exit (idempotent).
func (a *App) stopAutoScroll() {
	if a.autoScrollStop != nil {
		close(a.autoScrollStop)
		a.autoScrollStop = nil
	}
	a.autoScrollDir = 0
}

// handleAutoScroll runs once per autoScrollEvent: nudge the viewport in the
// armed direction and extend the selection to the edge row at the user's
// last known mouse column. Bails out (and stops the timer) if anything
// suggests the user is no longer drag-selecting (button released, menu
// opened, no active tab).
func (a *App) handleAutoScroll() {
	if a.autoScrollDir == 0 || a.dragMode != "editor" || a.anyModalOpen() {
		a.stopAutoScroll()
		return
	}
	tab := a.activeTabPtr()
	if tab == nil {
		a.stopAutoScroll()
		return
	}
	tab.Scroll(a.autoScrollDir)

	ex, _, ew, eh := a.editorRect()
	localX := a.lastDragX - ex
	if localX < 0 {
		localX = 0
	}
	if localX >= ew {
		localX = ew - 1
	}
	localY := eh - 1
	if a.autoScrollDir < 0 {
		localY = 0
	}
	pos, ok := tab.HitTest(localX, localY, ew, eh)
	if !ok {
		return
	}
	tab.MoveCursorTo(pos, true)
}

// selectWordAt selects the word under the buffer position p (or does
// nothing if p sits in whitespace / punctuation).
func (a *App) selectWordAt(tab *editor.Tab, p editor.Position) {
	line := tab.Buffer.LineRunes(p.Line)
	if len(line) == 0 {
		return
	}
	start := p.Col
	if start > len(line) {
		start = len(line)
	}
	for start > 0 && isWordChar(line[start-1]) {
		start--
	}
	end := p.Col
	for end < len(line) && isWordChar(line[end]) {
		end++
	}
	if start == end {
		return
	}
	tab.Anchor = editor.Position{Line: p.Line, Col: start}
	tab.Cursor = editor.Position{Line: p.Line, Col: end}
}

// isWordChar reports whether r is part of a "word" for double-click select.
// Intentionally simple ASCII-ish definition; covers the common cases.
func isWordChar(r rune) bool {
	return r == '_' ||
		(r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9')
}

// -----------------------------------------------------------------------------
// Tab + clipboard actions
// -----------------------------------------------------------------------------

// activeTabPtr returns the currently active *editor.Tab, or nil when there
// are no tabs open.
func (a *App) activeTabPtr() *editor.Tab {
	if a.activeTab < 0 || a.activeTab >= len(a.tabs) {
		return nil
	}
	return a.tabs[a.activeTab]
}

// absOr resolves a path to absolute, falling back to the input when that is impossible. Used so a
// relative rootDir never reaches the start page or active.json.
func absOr(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// flash sets a transient status message that displays for statusFlashFor
// before the status bar reverts to the active file's info.
func (a *App) flash(msg string) {
	a.statusMsg = msg
	a.statusUntil = time.Now().Add(statusFlashFor)
}

// OpenFile opens the file at path in a new tab — or switches to it if
// it is already open. Exported so main.go can seed the editor with the
// file the user named on the command line ("spiceedit foo.go"). Thin
// wrapper around openFile so internal callers keep using the lowercase
// name and the public surface stays small.
func (a *App) OpenFile(path string) { a.openFile(path) }

// openFile opens the file at path in a new tab — or switches to it if it is
// already open in another tab. Errors are surfaced as a flash message.
// Whatever the path resolves to, its parent becomes the active folder so
// the next New File from the main menu lands next to it.
func (a *App) openFile(path string) {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	a.setActiveFolder(filepath.Dir(path))
	if a.tree != nil {
		a.tree.ActiveFile = path
		// Reveal the file's location in the sidebar: expand every ancestor
		// directory and scroll the row into view. Without this, opening a
		// file via the finder (Esc-p) or the command line leaves the tree
		// collapsed at the top, so the active-file highlight is set on a
		// row nobody can see. listH mirrors Render's own list-area height
		// (sidebarH - 2) so the "already visible" guard inside Reveal uses
		// the same viewport the next paint will.
		_, _, _, sh := a.sidebarRect()
		listH := sh - 2
		if listH < 0 {
			listH = 0
		}
		a.tree.Reveal(path, listH)
	}
	for i, t := range a.tabs {
		if t.Path == path {
			a.activeTab = i
			return
		}
	}
	t, err := editor.NewTab(path)
	if err != nil {
		a.flash(fmt.Sprintf("Error: %v", err))
		return
	}
	a.tabs = append(a.tabs, t)
	a.activeTab = len(a.tabs) - 1
	a.refreshTabGitState(t)
	// Diagnostics generally do not arrive for a file the server has not been told about, so this
	// is what actually starts the flow. It also spawns the server on the first file of a language.
	a.lspDidOpen(t.Path, t.Buffer.String())
	a.flash(fmt.Sprintf("Opened %s", filepath.Base(path)))
}

// saveActiveTab writes the active tab's buffer to disk.
func (a *App) saveActiveTab() {
	a.saveTabAt(a.activeTab)
}

// saveTabAt saves the tab at idx. Returns true on success, false on
// any kind of failure (no tab, untitled, IO error). Failures flash a
// status message so the caller doesn't have to. Pulled out from
// saveActiveTab so the dirty-close modal can save a specific tab and
// branch on success — saving and then closing must not eat the user's
// work when the save itself failed.
func (a *App) saveTabAt(idx int) bool {
	if idx < 0 || idx >= len(a.tabs) {
		return false
	}
	tab := a.tabs[idx]
	if tab.Path == "" {
		a.flash("Saving untitled tabs is not supported yet")
		return false
	}
	if err := a.saveTabWithHistory(tab); err != nil {
		a.flash(fmt.Sprintf("Save failed: %v", err))
		return false
	}
	a.startGitRefresh()
	// The blame cache is keyed by line, and a save can move every line after an
	// edit — a stale entry would attribute the cursor's line to the wrong commit.
	a.invalidateBlame(tab.Path)
	// Lint-style servers (eslint, and anything shelling out to a linter) only run a full analysis
	// on save, so this is what makes their diagnostics appear at all.
	a.lspDidSave(tab.Path, tab.Buffer.String())
	a.flash(fmt.Sprintf("Saved %s", filepath.Base(tab.Path)))
	// Format-on-save runs after the disk write succeeds, so a broken
	// formatter never blocks the user's save from landing. The
	// formatter (when configured + trusted) reloads the buffer
	// asynchronously via formatDoneEvent — see format.go.
	a.runFormatOnSave(idx)
	return true
}

// saveTabWithHistory saves the file and hands its undo checkpoint to the writer.
func (a *App) saveTabWithHistory(tab *editor.Tab) error {
	snapshot, err := tab.SaveWithUndoSnapshot()
	if err == nil {
		a.queueUndoSnapshot(snapshot)
	}
	return err
}

// saveAllDirty walks every open tab and saves each dirty one. Returns
// true when every dirty tab saved successfully — used by the quit flow
// to decide whether it's safe to actually exit. The first failure
// short-circuits because there's no point cascading more failed saves
// past one we've already flashed about, and the user needs to react to
// the first error before deciding what to do with the rest.
func (a *App) saveAllDirty() bool {
	for i, tab := range a.tabs {
		if !tab.Dirty {
			continue
		}
		if !a.saveTabAt(i) {
			return false
		}
	}
	return true
}

// dirtyTabCount returns the number of tabs with unsaved changes.
// Used by the quit flow to decide whether to skip the modal entirely.
func (a *App) dirtyTabCount() int {
	n := 0
	for _, tab := range a.tabs {
		if tab.Dirty {
			n++
		}
	}
	return n
}

// requestCloseTab closes the tab at idx. A clean tab closes immediately;
// a dirty tab opens the unsaved-changes modal so the user can pick
// Save / Discard / Cancel. The Save path saves the buffer first and only
// closes the tab on success — a save error would otherwise silently lose
// the user's work.
func (a *App) requestCloseTab(idx int) {
	if idx < 0 || idx >= len(a.tabs) {
		return
	}
	tab := a.tabs[idx]
	if !tab.Dirty {
		a.closeTab(idx)
		return
	}
	name := filepath.Base(tab.Path)
	if name == "" || name == "." {
		name = "untitled"
	}
	a.openDirtyClose(
		"Unsaved changes",
		name+" has unsaved changes.",
		func(app *App) {
			// Save → close. saveTabAt flashes its own error, in which
			// case we keep the tab around so the user can react.
			if app.saveTabAt(idx) {
				app.closeTab(idx)
			}
		},
		func(app *App) { app.closeTab(idx) },
	)
}

// closeTab removes the tab at idx without any dirty-check.
func (a *App) closeTab(idx int) {
	if idx < 0 || idx >= len(a.tabs) {
		return
	}
	a.lspDidClose(a.tabs[idx].Path)
	a.tabs = append(a.tabs[:idx], a.tabs[idx+1:]...)
	if a.activeTab >= len(a.tabs) {
		a.activeTab = len(a.tabs) - 1
	}
	if a.activeTab < 0 {
		a.activeTab = 0
	}
	a.syncActiveTreeFile()
}

// copySelection puts the active tab's selection on the system clipboard
// (via OSC 52) and into the editor's internal clipboard.
func (a *App) copySelection() {
	tab := a.activeTabPtr()
	if tab == nil || !tab.HasSelection() {
		return
	}
	txt := tab.SelectionText()
	a.clipBuf = txt
	if err := clipboard.CopyToSystem(txt); err != nil {
		a.flash("Copied (system clipboard unavailable)")
		return
	}
	a.flash("Copied")
}

// cutSelection copies the selection then deletes it.
func (a *App) cutSelection() {
	tab := a.activeTabPtr()
	if tab == nil || !tab.HasSelection() {
		return
	}
	a.copySelection()
	tab.DeleteSelection()
}

// pasteClipboard inserts the editor's internal clipboard at the cursor.
// We can't read the system clipboard from a TUI, so external pastes have
// to come in through the user's terminal paste (Cmd-V / right-click paste).
func (a *App) pasteClipboard() {
	tab := a.activeTabPtr()
	if tab == nil {
		return
	}
	if a.clipBuf == "" {
		a.flash("Internal clipboard empty — paste from your terminal (Cmd-V)")
		return
	}
	tab.InsertString(a.clipBuf)
}

// -----------------------------------------------------------------------------
// Action menu
// -----------------------------------------------------------------------------

// openMenu shows the action modal. While it is up, the editor doesn't
// receive typed keys, and clicks outside the modal dismiss it. We pre-
// select the first enabled row so Down/Up/Enter keyboard navigation has
// somewhere sensible to start.
func (a *App) openMenu() {
	a.closeAllModals()
	a.menuOpen = true
	a.menuMoveSelection(1)
	// Open at the TOP, always. menuMoveSelection reveals whatever row it lands
	// on, and with no file open the first ENABLED row can be most of the way
	// down the list — so without this the menu would open already scrolled,
	// hiding its own first rows for no reason the user can see. The first arrow
	// press scrolls from here.
	a.menuScroll = 0
}

// menuMoveSelection advances hoveredMenuRow to the next (dir=+1) or
// previous (dir=-1) enabled menu item, wrapping around at the ends so the
// list feels continuous. Disabled items and dividers are skipped. If no
// item is currently enabled hoveredMenuRow stays -1.
func (a *App) menuMoveSelection(dir int) {
	items, _, _ := a.menuLayout()
	n := len(items)
	if n == 0 {
		return
	}
	start := a.hoveredMenuRow
	if start < 0 {
		// No current selection — start one step before the first row (for
		// Down) or one past the last (for Up) so the loop lands on the
		// first/last enabled item.
		if dir > 0 {
			start = -1
		} else {
			start = n
		}
	}
	for i := 1; i <= n; i++ {
		idx := ((start+dir*i)%n + n) % n
		if items[idx].enabled(a) {
			a.hoveredMenuRow = idx
			a.revealMenuRow(items[idx].relY)
			return
		}
	}
	a.hoveredMenuRow = -1
}

// revealMenuRow scrolls the menu so relY is inside the visible window. Keyboard
// navigation must never move the selection somewhere the user cannot see it —
// that reads as the arrow keys having stopped working.
func (a *App) revealMenuRow(relY int) {
	_, _, _, mh := a.menuModalRect()
	top, bottom := 1, mh-2 // inside the border rows
	if relY-a.menuScroll < top {
		a.menuScroll = relY - top
	}
	if relY-a.menuScroll > bottom {
		a.menuScroll = relY - bottom
	}
	if a.menuScroll < 0 {
		a.menuScroll = 0
	}
}

// menuActivate runs the currently-highlighted menu item, if any. It's the
// keyboard-Enter equivalent of clicking a row.
func (a *App) menuActivate() {
	items, _, _ := a.menuLayout()
	if a.hoveredMenuRow < 0 || a.hoveredMenuRow >= len(items) {
		return
	}
	item := items[a.hoveredMenuRow]
	if !item.enabled(a) {
		return
	}
	item.action(a)
}

// closeMenu hides the action modal without running any action.
func (a *App) closeMenu() {
	a.menuOpen = false
	a.hoveredMenuRow = -1
}

// updateMenuHover sets hoveredMenuRow to the index of the enabled menu row
// at (x, y), or to -1 when the mouse is over a disabled row, a divider, the
// title, or anywhere outside the modal.
func (a *App) updateMenuHover(x, y int) {
	a.hoveredMenuRow = -1
	mx, my, mw, mh := a.menuModalRect()
	if x < mx || x >= mx+mw || y < my || y >= my+mh {
		return
	}
	relY := y - my + a.menuScroll
	items, _, _ := a.menuLayout()
	for i, item := range items {
		if item.relY == relY && item.enabled(a) {
			a.hoveredMenuRow = i
			return
		}
	}
}

// hasTab reports whether there is an active tab to act on.
func (a *App) hasTab() bool { return a.activeTabPtr() != nil }

// hasSavableTab reports whether the active tab is one we can persist —
// it must exist, have a path on disk, and not be a read-only image
// preview. Used by Save and Save & Close.
func (a *App) hasSavableTab() bool {
	t := a.activeTabPtr()
	return t != nil && t.Path != "" && !t.IsImage()
}

// hasFileTab reports whether the active tab is backed by a real file
// (text or image). Used by Rename / Delete which act on the file
// regardless of how the tab is rendered.
func (a *App) hasFileTab() bool {
	t := a.activeTabPtr()
	return t != nil && t.Path != ""
}

// hasSelection reports whether the active tab has a non-empty selection.
func (a *App) hasSelection() bool {
	t := a.activeTabPtr()
	return t != nil && t.HasSelection()
}

// hasCommentableTab reports whether the active tab is editable text with a
// known single-line comment marker.
func (a *App) hasCommentableTab() bool {
	t := a.activeTabPtr()
	if t == nil || t.IsImage() {
		return false
	}
	_, ok := editor.LineCommentPrefix(t.Path)
	return ok
}

// hasClipboard reports whether the editor's internal clipboard has content
// to paste.
func (a *App) hasClipboard() bool { return a.clipBuf != "" }

// hasUndo reports whether the active tab has anything to undo. Used to
// enable / disable the Undo row in the action menu.
func (a *App) hasUndo() bool {
	t := a.activeTabPtr()
	return t != nil && t.CanUndo()
}

// hasRedo reports whether the active tab has anything to redo.
func (a *App) hasRedo() bool {
	t := a.activeTabPtr()
	return t != nil && t.CanRedo()
}

// hasRevert reports whether the active tab differs from its on-open
// (or last-reload) baseline — i.e. there is something to revert.
func (a *App) hasRevert() bool {
	t := a.activeTabPtr()
	return t != nil && t.CanRevert()
}

// menuUndo rolls the active tab back one undo step.
func (a *App) menuUndo() {
	a.closeMenu()
	t := a.activeTabPtr()
	if t == nil {
		return
	}
	if !t.Undo() {
		a.flash("Nothing to undo")
	}
}

// menuRedo re-applies the most recently undone step.
func (a *App) menuRedo() {
	a.closeMenu()
	t := a.activeTabPtr()
	if t == nil {
		return
	}
	if !t.Redo() {
		a.flash("Nothing to redo")
	}
}

// menuRevert rewinds the active tab all the way back to the buffer
// state we captured the moment the file was opened (or last reloaded).
// The pre-revert state goes onto the undo stack so an accidental click
// is recoverable with one Undo.
func (a *App) menuRevert() {
	a.closeMenu()
	t := a.activeTabPtr()
	if t == nil {
		return
	}
	if !t.RevertFile() {
		a.flash("File matches its on-open state — nothing to revert")
		return
	}
	a.flash("Reverted to on-open state — Undo to recover")
}

// runCustomAction executes the custom action at idx. When the action
// declares prompts, the form modal opens first and the shell command
// runs only after the user submits — values are exported as KEY=VALUE
// env vars named after each prompt's Key. When prompts is empty the
// command runs immediately (the historical behaviour) and the action
// requires an open tab so $FILE / $FILENAME aren't blank.
//
// Either path runs in a goroutine so a slow scp / ssh can't freeze
// the UI; completion fires a customActionDoneEvent the main loop
// turns into a flash on success or an info modal on failure.
func (a *App) runCustomAction(idx int) {
	a.closeMenu()
	if idx < 0 || idx >= len(a.customActions) {
		return
	}
	act := a.customActions[idx]

	// No "is a file open?" guard: custom actions are user-defined
	// shell, and we don't second-guess what their command line
	// needs. A $FILE-dependent command run without a tab open will
	// fail with a real error and route through the info modal,
	// which is more honest than disabling actions like
	// "brew upgrade ..." that don't touch FILE at all.
	if len(act.Prompts) == 0 {
		a.execCustomAction(act, nil)
		return
	}

	a.openForm(act.Label, act.Prompts, func(app *App, values map[string]string) {
		app.execCustomAction(act, values)
	})
}

// execCustomAction is the actual shell-out. Pulled out of
// runCustomAction so both the prompt-less and prompted paths share
// the env-var, logging, and event-posting wiring without diverging.
func (a *App) execCustomAction(act customactions.Action, promptValues map[string]string) {
	vars := a.captureActionVars()
	env := append(os.Environ(), vars.envSlice()...)
	env = append(env, promptValuesEnv(act.Prompts, promptValues)...)

	a.flash(act.Label + "…")
	scr := a.screen
	go func() {
		started := time.Now()
		cmd := exec.Command("sh", "-c", act.Command)
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()
		duration := time.Since(started)

		// Always log — success or failure — so the user can scroll
		// back through actions.log when something goes sideways.
		// Best-effort: a log-write failure must not eat the action's
		// real error.
		_ = customactions.AppendLog(customactions.LogPath(), customactions.RunRecord{
			Time:     started,
			Duration: duration,
			Label:    act.Label,
			Command:  act.Command,
			File:     vars.File,
			Filename: vars.Filename,
			ExitErr:  runErr,
			Output:   out,
		})

		_ = scr.PostEvent(&customActionDoneEvent{
			when:   time.Now(),
			label:  act.Label,
			err:    runErr,
			output: out,
		})
	}()
}

// menuSave runs the Save action and dismisses the menu.
func (a *App) menuSave() {
	a.closeMenu()
	a.saveActiveTab()
}

// menuSaveAndClose saves the active tab and then closes it. If the save
// fails the close is aborted so we don't lose the user's edits.
func (a *App) menuSaveAndClose() {
	a.closeMenu()
	tab := a.activeTabPtr()
	if tab == nil || tab.Path == "" {
		return
	}
	if err := a.saveTabWithHistory(tab); err != nil {
		a.flash(fmt.Sprintf("Save failed: %v", err))
		return
	}
	a.flash(fmt.Sprintf("Saved %s — closed", filepath.Base(tab.Path)))
	a.closeTab(a.activeTab)
	a.startGitRefresh()
}

// menuClose closes the active tab via the same dirty-tab confirmation flow
// used by clicking the × on the tab.
func (a *App) menuClose() {
	a.closeMenu()
	a.requestCloseTab(a.activeTab)
}

// menuCopy copies the current selection.
func (a *App) menuCopy() {
	a.closeMenu()
	a.copySelection()
}

// menuCut cuts the current selection.
func (a *App) menuCut() {
	a.closeMenu()
	a.cutSelection()
}

// menuPaste pastes the editor's internal clipboard at the cursor.
func (a *App) menuPaste() {
	a.closeMenu()
	a.pasteClipboard()
}

// menuToggleLineComment comments or uncomments the active line selection.
func (a *App) menuToggleLineComment() {
	a.closeMenu()
	tab := a.activeTabPtr()
	if tab == nil || tab.IsImage() {
		return
	}
	changed, ok := tab.ToggleLineComment()
	if !ok {
		a.flash("No line comment syntax for this file")
		return
	}
	if !changed {
		a.flash("No non-blank lines to comment")
		return
	}
	a.flash("Toggled line comment")
}

// menuToggleBlockComment wraps the selection (or the cursor line) in the
// language's block-comment delimiters, or unwraps it when already wrapped.
//
// Menu-and-palette only, with no leader key: every lowercase rune in the leader
// table is taken or reserved, and Esc / already belongs to the line-comment
// toggle, which is the one people reach for. A row here is reachable from the
// command palette for free, because paletteCommands derives from menuLayout.
func (a *App) menuToggleBlockComment() {
	a.closeMenu()
	tab := a.activeTabPtr()
	if tab == nil || tab.IsImage() {
		return
	}
	changed, ok := tab.ToggleBlockComment()
	if !ok {
		a.flash("No block comment syntax for this file")
		return
	}
	if !changed {
		a.flash("Nothing to wrap in a block comment")
		return
	}
	a.flash("Toggled block comment")
}

// menuToggleSidebar shows or hides the file explorer panel. The editor and
// tab bar reflow to fill the freed cells when the panel is hidden, and
// snap back when it returns.
func (a *App) menuToggleSidebar() {
	a.closeMenu()
	// Single-file mode has no file tree, so there's nothing to show or
	// hide. The menu row is hidden (hasTree), but the Esc-t leader reaches
	// here directly — guard it so the toggle can't flip sidebarShown true
	// and send draw() into a.tree.Render on a nil tree.
	if a.tree == nil {
		a.flash("No file explorer in single-file mode")
		return
	}
	// When the pane is too narrow the tree is already auto-hidden, so flipping the preference
	// looks like the toggle did nothing. Say why instead of silently no-op-ing.
	if a.sidebarShown && a.width < treeNeeds {
		a.flash(fmt.Sprintf("File explorer is hidden automatically below %d columns (pane is %d)",
			treeNeeds, a.width))
		return
	}
	a.sidebarShown = !a.sidebarShown
}

// sidebarToggleLabel returns the label the toggle row should display given
// the current sidebar state. Drawn dynamically by drawMenu.
func (a *App) sidebarToggleLabel() string {
	// Reflect what is on screen, not just the preference: with the tree auto-hidden by a narrow
	// pane, offering "Hide file explorer" would be describing something the user cannot see.
	if a.sidebarShown && !a.sidebarVisible() {
		return "File explorer (hidden - pane too narrow)"
	}
	if a.sidebarShown {
		return "Hide file explorer"
	}
	return "Show file explorer"
}

// menuQuit exits the editor. When any tab has unsaved changes, opens the
// dirty-close modal so the user can pick Save (save all then quit),
// Discard (quit anyway), or Cancel. With no dirty tabs we exit straight
// away.
func (a *App) menuQuit() {
	a.closeMenu()
	dirty := a.dirtyTabCount()
	if dirty == 0 {
		a.quit = true
		return
	}
	var message string
	if dirty == 1 {
		// Find the one dirty tab so we can name it in the modal.
		for _, tab := range a.tabs {
			if tab.Dirty {
				name := filepath.Base(tab.Path)
				if name == "" || name == "." {
					name = "untitled"
				}
				message = name + " has unsaved changes. Save before quitting?"
				break
			}
		}
	} else {
		message = fmt.Sprintf("%d files have unsaved changes. Save all before quitting?", dirty)
	}
	a.openDirtyClose(
		"Unsaved changes",
		message,
		func(app *App) {
			// Only quit if every save succeeded — a half-saved exit
			// would silently lose work on whichever tab failed.
			if app.saveAllDirty() {
				app.quit = true
			}
		},
		func(app *App) { app.quit = true },
	)
}

// -----------------------------------------------------------------------------
// Drawing
// -----------------------------------------------------------------------------

// draw paints the entire screen. Called once per event in the main loop.
// The action modal — if open — is drawn last so it sits on top of everything.
func (a *App) draw() {
	a.screen.Clear()

	if a.width < minWidth || a.height < minHeight {
		a.drawTooSmall()
		return
	}

	if a.sidebarVisible() {
		sx, sy, sw, sh := a.sidebarRect()
		a.tree.Render(a.screen, a.theme, sx, sy, sw, sh)
		a.drawSplitter()
	}

	a.drawTabBar()

	if tab := a.activeTabPtr(); tab != nil {
		ex, ey, ew, eh := a.editorRect()
		tab.Bookmarks = a.bookmarkedLines(tab.Path)
		tab.Render(a.screen, a.theme, ex, ey, ew, eh)
		// Document highlight draws BEFORE diagnostics: a squiggle under an actual
		// mistake must always win the eye over a tint that's just saying "this word
		// again".
		a.drawDocumentHighlights()
		// Conflict tints sit between the two for the same reason: a region
		// tint says "this block is contested", which must not out-shout a
		// squiggle under an actual mistake. Backgrounds only, so the syntax
		// foreground under it survives.
		a.drawConflictRegions()
		// After Render, so the underline sits on top of the syntax colours rather than being
		// overwritten by them.
		a.drawDiagnostics()
		// The debugger's gutter goes on last of the gutter painters: where
		// execution is stopped RIGHT NOW must win the cell over a breakpoint
		// glyph or a git change bar. See drawDebugGutter for why this is an
		// overlay rather than an editor.Mark.
		a.drawDebugGutter()
		a.maybeRequestBlame()
		a.drawInlineBlame(ex, ey, ew, eh)
	} else {
		a.drawStartPage()
	}
	// Inline suggestion ghost text: after Tab.Render and every other editor
	// overlay, because it shifts the cells already painted right of the cursor
	// and must carry their styling with them. Outside the branch above so the
	// request in flight is still settled when the last tab has just closed.
	a.drawInline()

	if a.findOpen {
		a.drawFindBar()
	}
	a.drawStatusBar()

	// Modal layering, bottom-up. Only one of these is open at a time
	// (closeAllModals enforces it), but the order still matters so a
	// future contributor can't accidentally double-open them.
	if a.menuOpen {
		a.drawMenu()
	}
	if a.contextOpen {
		a.drawContext()
	}
	if a.paletteOpen {
		a.drawPalette()
	}
	if a.completionOpen {
		a.drawCompletion()
	}
	if a.promptOpen {
		a.drawPrompt()
	}
	if a.confirmOpen {
		a.drawConfirm()
	}
	if a.dirtyOpen {
		a.drawDirtyClose()
	}
	if a.formOpen {
		a.drawForm()
	}
	if a.finderOpen {
		a.drawFinder()
	}
}

// iconsOn reports whether Nerd Font glyphs should render in places
// outside the file tree (e.g. the tab bar). The single source of
// truth is the file tree — App.loadSpiceConfig stamped the resolved
// auto/on/off decision onto t.IconsEnabled there, so consulting the
// tree keeps tabs and tree perfectly in sync (turning icons off via
// config.json hides them everywhere at once).
func (a *App) iconsOn() bool {
	return a.tree != nil && a.tree.IconsEnabled
}

// layoutTabs computes the tabRect geometry for every tab. Tabs are rendered
// to the right of the menu button, in the format:
//
//	" <dirty><icon? ><name> × " — a single space pad, two-cell dirty slot
//	(dot+space, or two spaces), an optional Nerd Font glyph + 1-space
//	separator (only when icons are enabled), the file name, a separator
//	space, the close ×, and a trailing space.
func (a *App) layoutTabs() []tabRect {
	out := make([]tabRect, 0, len(a.tabs))
	cursor := a.sidebarW() + menuButtonWidth
	iconW := 0
	if a.iconsOn() {
		iconW = 2 // glyph + space
	}
	for i, t := range a.tabs {
		nameLen := len([]rune(t.DisplayName()))
		w := 1 + 2 + iconW + nameLen + 1 + 1 + 1 // pad+dirty+icon?+name+space+×+pad
		out = append(out, tabRect{
			Index:  i,
			X:      cursor,
			Width:  w,
			CloseX: cursor + 1 + 2 + iconW + nameLen + 1,
		})
		cursor += w
	}
	return out
}

// drawTabBar paints the tab bar across the top of the editor area: first
// the menu button (≡), then any open tabs.
func (a *App) drawTabBar() {
	tx, ty, tw, _ := a.tabBarRect()
	barStyle := tcell.StyleDefault.Background(a.theme.SidebarBG).Foreground(a.theme.Muted)
	for cx := tx; cx < tx+tw; cx++ {
		a.screen.SetContent(cx, ty, ' ', nil, barStyle)
	}

	a.drawMenuButton()

	rects := a.layoutTabs()
	a.lastTabRects = rects
	for _, r := range rects {
		active := r.Index == a.activeTab
		bg := a.theme.SidebarBG
		fg := a.theme.Muted
		if active {
			bg = a.theme.BG
			fg = a.theme.Text
		}
		st := tcell.StyleDefault.Background(bg).Foreground(fg)
		if active {
			st = st.Bold(true)
		}
		// Background.
		for cx := r.X; cx < r.X+r.Width; cx++ {
			if cx >= tx+tw {
				break
			}
			a.screen.SetContent(cx, ty, ' ', nil, st)
		}
		tab := a.tabs[r.Index]
		col := r.X + 1
		if tab.Dirty {
			a.screen.SetContent(col, ty, '●', nil, st.Foreground(a.theme.Modified))
		}
		col += 2 // skip dirty slot.
		// Per-language Nerd Font glyph between the dirty dot and the
		// filename — only when icons are enabled. Coloured the same
		// way the file tree glyphs are (icons.ColorFor) so the eye
		// connects "this tab" to "that row in the tree" instantly.
		if a.iconsOn() {
			name := tab.DisplayName()
			glyph := icons.For(name, false, false)
			gfg := icons.ColorFor(name, false, fg)
			gst := tcell.StyleDefault.Background(bg).Foreground(gfg)
			if active {
				gst = gst.Bold(true)
			}
			for _, gr := range glyph {
				if col >= tx+tw {
					break
				}
				a.screen.SetContent(col, ty, gr, nil, gst)
				col++
			}
			col++ // separator space after glyph
		}
		for _, ru := range tab.DisplayName() {
			if col >= tx+tw {
				break
			}
			a.screen.SetContent(col, ty, ru, nil, st)
			col++
		}
		col++ // separator space before ×
		if col < tx+tw {
			closeStyle := st.Foreground(a.theme.Muted)
			if active {
				closeStyle = st.Foreground(a.theme.Subtle)
			}
			a.screen.SetContent(col, ty, '×', nil, closeStyle)
		}
	}
}

// drawSplitter paints a 1-column vertical line at the right edge of the
// sidebar. Idle it sits in Subtle grey; while the user is dragging it
// brightens to Accent so the active grab handle is unmistakable.
func (a *App) drawSplitter() {
	x := a.splitterX()
	if x < 0 {
		return
	}
	fg := a.theme.Subtle
	if a.dragMode == "sidebar" {
		fg = a.theme.Accent
	}
	style := tcell.StyleDefault.Background(a.theme.SidebarBG).Foreground(fg)
	for y := 0; y < a.height-1; y++ {
		a.screen.SetContent(x, y, '│', nil, style)
	}
}

// drawMenuButton paints the ≡ icon in the leftmost cells of the tab bar.
// It's deliberately big and accent-coloured so it reads as a button.
func (a *App) drawMenuButton() {
	mx, my, mw, _ := a.menuButtonRect()
	bg := a.theme.SidebarBG
	fg := a.theme.Accent
	if a.menuOpen {
		// Visually press the button while the menu is up.
		bg = a.theme.Accent
		fg = a.theme.BG
	}
	style := tcell.StyleDefault.Background(bg).Foreground(fg).Bold(true)
	for cx := mx; cx < mx+mw; cx++ {
		a.screen.SetContent(cx, my, ' ', nil, style)
	}
	// Center the ≡ glyph in the button's mw cells.
	a.screen.SetContent(mx+mw/2, my, '≡', nil, style)
}

// drawStatusBar paints the bottom status bar.
func (a *App) drawStatusBar() {
	sx, sy, sw, _ := a.statusRect()
	bg := a.theme.StatusBG
	fg := a.theme.BG
	style := tcell.StyleDefault.Background(bg).Foreground(fg).Bold(true)
	for cx := sx; cx < sx+sw; cx++ {
		a.screen.SetContent(cx, sy, ' ', nil, style)
	}

	// Right-side text: current git branch when we're inside a repo. Drawn
	// first so the left-side text can be clipped against it and the two
	// pieces never overlap on a narrow window.
	var rightWidth int
	if a.gitBranch != "" {
		right := " " + a.gitBranch + " "
		rw := len([]rune(right))
		if rw < sw {
			drawAt(a.screen, sx+sw-rw, sy, right, style)
			rightWidth = rw
		}
	}

	// LSP status tag, drawn next to the left of the branch. The status bar
	// is shared with the git branch and the diagnostics summary, so this
	// clips against whatever rightWidth the branch already claimed rather
	// than ever overlapping it.
	if tag := a.lspStatusText(); tag != "" {
		avail := sw - rightWidth
		if avail >= 3 { // room for at least " x "
			trimmed := trimRunes(tag, avail-2)
			right := " " + trimmed + " "
			rw := len([]rune(right))
			drawAt(a.screen, sx+sw-rightWidth-rw, sy, right, style)
			rightWidth += rw
		}
	}

	// Left-side text: status flash, file info, or root dir.
	var left string
	if time.Now().Before(a.statusUntil) && a.statusMsg != "" {
		left = " " + a.statusMsg
	} else if tab := a.activeTabPtr(); tab != nil {
		if tab.IsImage() && tab.Image != nil {
			b := tab.Image.Bounds()
			left = fmt.Sprintf(" %s · %d×%d · %s",
				strings.ToUpper(tab.ImageFmt), b.Dx(), b.Dy(), filepath.Base(tab.Path))
		} else {
			lang := detectLangLabel(tab.Path)
			dirty := ""
			if tab.Dirty {
				dirty = " · ●"
			}
			left = fmt.Sprintf(" %s · Ln %d, Col %d · %d lines%s",
				lang, tab.Cursor.Line+1, tab.Cursor.Col+1, tab.Buffer.LineCount(), dirty)
			// A live debug session outranks the diagnostics summary: while the
			// program is stopped, "where am I" is the thing the user is
			// actually reading this bar for.
			if dbg := a.debugStatus(); dbg != "" {
				left += " · " + dbg
			}
			// The underline says WHERE the problem is; this says what it is. Without somewhere to
			// read the message, a squiggle is only half a feature.
			if diag := a.diagnosticStatus(); diag != "" {
				left += " · " + diag
			}
		}
	} else {
		left = " " + filepath.Base(a.rootDir)
	}
	// One cell of breathing room between left and right text so they
	// don't visually butt up against each other on a tight terminal.
	leftMax := sw - rightWidth
	if rightWidth > 0 {
		leftMax--
	}
	if leftMax < 0 {
		leftMax = 0
	}
	drawStatusText(a.screen, sx, sy, leftMax, left, style)
}

// drawTooSmall paints a centred error message when the terminal window is
// smaller than the editor's minimum supported size.
func (a *App) drawTooSmall() {
	style := tcell.StyleDefault.Background(a.theme.BG).Foreground(a.theme.Error).Bold(true)
	for cy := 0; cy < a.height; cy++ {
		for cx := 0; cx < a.width; cx++ {
			a.screen.SetContent(cx, cy, ' ', nil,
				tcell.StyleDefault.Background(a.theme.BG))
		}
	}
	msg := "Window too small — please resize"
	cy := a.height / 2
	cx := (a.width - len([]rune(msg))) / 2
	if cx < 0 {
		cx = 0
	}
	for i, r := range msg {
		if cx+i >= a.width {
			break
		}
		a.screen.SetContent(cx+i, cy, r, nil, style)
	}
	a.screen.HideCursor()
}

// drawMenu renders the action modal centered in the window. The
// item / divider / height layout comes from menuLayout so adding
// custom actions or new built-in groups doesn't require touching this
// function.
func (a *App) drawMenu() {
	mx, my, mw, mh := a.menuModalRect()
	items, dividers, _ := a.menuLayout()

	bg := a.theme.LineHL
	bgStyle := tcell.StyleDefault.Background(bg).Foreground(a.theme.Text)
	borderStyle := tcell.StyleDefault.Background(bg).Foreground(a.theme.Subtle)
	titleStyle := tcell.StyleDefault.Background(bg).Foreground(a.theme.Accent).Bold(true)
	mutedStyle := tcell.StyleDefault.Background(bg).Foreground(a.theme.Muted)
	chevronStyle := tcell.StyleDefault.Background(bg).Foreground(a.theme.AccentSoft)

	// Fill the entire modal rect with the modal bg.
	for cy := my; cy < my+mh; cy++ {
		for cx := mx; cx < mx+mw; cx++ {
			a.screen.SetContent(cx, cy, ' ', nil, bgStyle)
		}
	}

	// Outer border.
	a.screen.SetContent(mx, my, '┌', nil, borderStyle)
	a.screen.SetContent(mx+mw-1, my, '┐', nil, borderStyle)
	a.screen.SetContent(mx, my+mh-1, '└', nil, borderStyle)
	a.screen.SetContent(mx+mw-1, my+mh-1, '┘', nil, borderStyle)
	for cx := mx + 1; cx < mx+mw-1; cx++ {
		a.screen.SetContent(cx, my, '─', nil, borderStyle)
		a.screen.SetContent(cx, my+mh-1, '─', nil, borderStyle)
	}
	for cy := my + 1; cy < my+mh-1; cy++ {
		a.screen.SetContent(mx, cy, '│', nil, borderStyle)
		a.screen.SetContent(mx+mw-1, cy, '│', nil, borderStyle)
	}

	// Horizontal dividers between action groups. The dy list comes from
	// menuLayout — including the always-on row under the title — so it
	// stays in sync with whatever rows are actually being drawn.
	for _, dy := range dividers {
		cy := my + dy
		a.screen.SetContent(mx, cy, '├', nil, borderStyle)
		a.screen.SetContent(mx+mw-1, cy, '┤', nil, borderStyle)
		for cx := mx + 1; cx < mx+mw-1; cx++ {
			a.screen.SetContent(cx, cy, '─', nil, borderStyle)
		}
	}

	// Title row: " Menu" on the left, "esc " on the right.
	drawAt(a.screen, mx+1, my+1, " Menu", titleStyle)
	hint := "esc "
	drawAt(a.screen, mx+mw-1-len([]rune(hint)), my+1, hint, mutedStyle)

	// Version stamp baked into the bottom border, right-aligned. A small
	// pad of dashes is left between the version text and the corner so it
	// reads as part of the frame rather than a label awkwardly butted up
	// against the border.
	verLabel := " v" + version.Version + " "
	verLen := len([]rune(verLabel))
	verX := mx + mw - 2 - verLen
	if verX > mx+1 {
		drawAt(a.screen, verX, my+mh-1, verLabel, mutedStyle)
	}

	// Action rows. Hovered (enabled) rows get a tinted full-width
	// background so they read like a hovered button in a GUI menu.
	hoverBg := a.theme.Selection
	hoverStyle := tcell.StyleDefault.Background(hoverBg).Foreground(a.theme.Text).Bold(true)
	hoverChevStyle := tcell.StyleDefault.Background(hoverBg).Foreground(a.theme.AccentSoft).Bold(true)
	for i, item := range items {
		cy := my + item.relY - a.menuScroll
		if cy <= my || cy >= my+mh-1 {
			continue
		}
		enabled := item.enabled(a)
		hovered := enabled && i == a.hoveredMenuRow

		var labelStyle, chevStyle, shortcutStyle tcell.Style
		switch {
		case hovered:
			// Paint the row's interior with the hover background first.
			for cx := mx + 1; cx < mx+mw-1; cx++ {
				a.screen.SetContent(cx, cy, ' ', nil, hoverStyle)
			}
			labelStyle = hoverStyle
			chevStyle = hoverChevStyle
			shortcutStyle = tcell.StyleDefault.Background(hoverBg).Foreground(a.theme.Muted).Bold(true)
		case enabled:
			labelStyle = bgStyle
			chevStyle = chevronStyle
			shortcutStyle = mutedStyle
		default:
			labelStyle = mutedStyle
			chevStyle = mutedStyle
			shortcutStyle = mutedStyle
		}
		// Dynamic label (e.g. the file-explorer toggle row) takes precedence
		// over the static one when present.
		label := item.label
		if item.labelFor != nil {
			label = item.labelFor(a)
		}
		drawAt(a.screen, mx+2, cy, "▸", chevStyle)
		if item.shortcut == "" {
			drawAt(a.screen, mx+4, cy, label, labelStyle)
			continue
		}
		shortcutX := mx + mw - 2 - runeLen(item.shortcut)
		label = trimRunes(label, shortcutX-(mx+4)-2)
		drawAt(a.screen, mx+4, cy, label, labelStyle)
		drawAt(a.screen, shortcutX, cy, item.shortcut, shortcutStyle)
	}

	a.screen.HideCursor()
}

// drawStatusText writes s left-aligned into the status bar at (x, y) with a
// max width of maxW cells. Truncates rather than wraps.
func drawStatusText(scr tcell.Screen, x, y, maxW int, s string, st tcell.Style) {
	col := 0
	for _, r := range s {
		if col >= maxW {
			return
		}
		scr.SetContent(x+col, y, r, nil, st)
		col++
	}
}

// drawAt writes s starting at (x, y) without bounds checking. Callers are
// expected to keep the string within the rectangle they're drawing into.
func drawAt(scr tcell.Screen, x, y int, s string, st tcell.Style) {
	col := 0
	for _, r := range s {
		scr.SetContent(x+col, y, r, nil, st)
		col++
	}
}

// trimRunes shortens s to max visible cells, reserving the final cell for an
// ellipsis when truncation is needed.
func trimRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if runeLen(s) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	rs := []rune(s)
	return string(rs[:max-1]) + "…"
}

// detectLangLabel returns a short label for the active file's language —
// just the file extension, or "text" when there is no path or extension.
func detectLangLabel(path string) string {
	if path == "" {
		return "text"
	}
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" {
		return "text"
	}
	return ext
}
