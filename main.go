// =============================================================================
// File: main.go
// Author: Spicer Matthews <spicer@cloudmanic.com>
// Created: 2026-04-29
// Copyright: 2026 Cloudmanic, LLC. All rights reserved.
// =============================================================================

// Command spiceedit is SpiceEdit — an opinionated, mouse-first terminal code editor.
// It is designed for the SSH-into-a-box workflow: a single static binary,
// drop it on the remote host, run it inside tmux/zellij, and you get a
// VS-Code-shaped UI (file tree, tabs, syntax highlighting, status bar) you
// can drive almost entirely with the mouse.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudmanic/spice-edit/internal/app"
	"github.com/cloudmanic/spice-edit/internal/state"
	"github.com/cloudmanic/spice-edit/internal/version"
)

// cliAction is the high-level decision the arg parser hands back: edit
// (start the editor), version (print and exit), or help (print and exit).
// Pulling this out of main keeps the arg-resolution pure and testable
// without dragging in tcell.
type cliAction string

const (
	actionEdit    cliAction = "edit"
	actionVersion cliAction = "version"
	actionHelp    cliAction = "help"
	actionOpenAt  cliAction = "open-at"
	actionDebug   cliAction = "debug"

	actionCapabilities cliAction = "capabilities"
)

// exitNoEditor is the status a handoff command exits with when it wrote its
// request but no running editor is registered to pick it up. Distinct from 1
// (the request could not be written) so a script can tell "queued, nobody home"
// from "failed".
const exitNoEditor = 3

// Wire-format versions advertised by --capabilities. They describe
// debug-session.json and docs/viz-schema-v1.json; bump only with those.
const (
	capabilitiesSchema = 1 // the shape of the --capabilities document itself
	debugSessionSchema = 1
	vizSchema          = 1
)

// cliResult bundles everything resolveArgs hands back: which top-level
// action to run, where to root the editor, which file (if any) to open
// in the first tab, and any user-facing error to surface before exit.
type cliResult struct {
	Action   cliAction
	RootDir  string
	OpenFile string // empty when no file was named (or for non-edit actions)

	// DebugAction is the verb for actionDebug, already validated against
	// state.ValidDebugAction. Empty for every other action.
	DebugAction string
	DebugNode   string
	// DebugConfig is `start --config NAME`: the launch.json configuration to
	// run without opening the picker.
	DebugConfig string
	// DebugQuery is set for the two actions that ANSWER (evaluate, frames):
	// the request is sent and the editor's JSON reply is printed.
	DebugQuery *state.DebugRequest

	Err error
}

// resolveArgs parses the editor's tiny CLI surface. The argument can be:
//
//   - a flag (--version / -v / --help / -h) → print-and-exit action
//   - a directory path → use as the editor's root
//   - a file path → root at the file's parent dir, open the file in a tab
//   - a missing path → assume "spiceedit foo.go" means "create foo.go" —
//     same intuition as `vim foo.go` on a non-existent file.
//
// Pure function; no IO beyond os.Stat. Returns a result the caller acts
// on — keeps main() short and lets tests pin behavior without launching
// a real tcell screen.
func resolveArgs(args []string) cliResult {
	if len(args) == 0 {
		return cliResult{Action: actionEdit, RootDir: "."}
	}
	switch args[0] {
	case "--version", "-v", "-V", "version":
		return cliResult{Action: actionVersion}
	case "--help", "-h", "help":
		return cliResult{Action: actionHelp}
	case "--capabilities":
		return cliResult{Action: actionCapabilities}
	case "--open-at":
		// Ask an ALREADY-RUNNING editor to jump to a location, rather than
		// starting a second one. This is the reverse of the active-file
		// contract: panels read active.json to follow the cursor, and write an
		// open-request to move it. It is what lets the Review panel hand a
		// `path:line` from the agent diff straight into a real editor.
		if len(args) < 2 {
			return cliResult{Err: errors.New("--open-at needs a path, optionally as path:line:col")}
		}
		return cliResult{Action: actionOpenAt, OpenFile: args[1]}
	case "--debug":
		// Drive an ALREADY-RUNNING editor's debugger. Same mechanism as
		// --open-at, one file over: the Debug panel mirrors the session out of
		// debug-session.json and writes the next step back through here, so the
		// panel never has to speak the debug adapter protocol itself.
		if len(args) < 2 {
			return cliResult{Err: errors.New("--debug needs an action: " +
				strings.Join(state.DebugActions(), " | "))}
		}
		// Refused HERE rather than by the editor, which has nowhere to complain
		// to: a mistyped verb would otherwise be a key that silently did nothing.
		if !state.ValidDebugAction(args[1]) {
			return cliResult{Err: fmt.Errorf("unknown debug action %q — want one of: %s",
				args[1], strings.Join(state.DebugActions(), " | "))}
		}
		res := cliResult{Action: actionDebug, DebugAction: args[1]}
		if state.IsDebugQuery(args[1]) {
			q, err := state.ParseDebugQuery(args[1], args[2:])
			if err != nil {
				return cliResult{Err: err}
			}
			res.DebugQuery = &q
			return res
		}
		if args[1] == state.DebugActionStart {
			// start [FILE[:LINE]] [--config NAME], flags in either order.
			rest := args[2:]
			for i := 0; i < len(rest); i++ {
				switch {
				case rest[i] == "--config":
					if i+1 >= len(rest) || rest[i+1] == "" {
						return cliResult{Err: errors.New("--config needs a launch.json configuration name")}
					}
					i++
					res.DebugConfig = rest[i]
				case strings.HasPrefix(rest[i], "--config="):
					res.DebugConfig = strings.TrimPrefix(rest[i], "--config=")
					if res.DebugConfig == "" {
						return cliResult{Err: errors.New("--config needs a launch.json configuration name")}
					}
				case strings.HasPrefix(rest[i], "-"):
					return cliResult{Err: fmt.Errorf("unknown option %q for --debug start", rest[i])}
				case res.OpenFile == "":
					res.OpenFile = rest[i]
				default:
					return cliResult{Err: errors.New("--debug start takes one FILE[:LINE]")}
				}
			}
			return res
		}
		if len(args) > 2 {
			res.OpenFile = args[2]
		}
		if args[1] == state.DebugActionTest {
			if res.OpenFile == "" {
				return cliResult{Err: errors.New("--debug test needs FILE::NODE")}
			}
			file, node, ok := strings.Cut(res.OpenFile, "::")
			if !ok || file == "" || node == "" {
				return cliResult{Err: errors.New("--debug test needs FILE::NODE")}
			}
			res.OpenFile, res.DebugNode = file, node
		}
		if args[1] == state.DebugActionToggleBreakpoint && res.OpenFile == "" {
			return cliResult{Err: errors.New("--debug toggle-breakpoint needs a location as file:line")}
		}
		return res
	}

	target := args[0]
	info, err := os.Stat(target)
	switch {
	case err == nil && info.IsDir():
		return cliResult{Action: actionEdit, RootDir: target}
	case err == nil:
		// Existing file — root at its parent so the file tree shows
		// useful context, then open the file as the first tab.
		dir := filepath.Dir(target)
		if dir == "" {
			dir = "."
		}
		return cliResult{Action: actionEdit, RootDir: dir, OpenFile: target}
	case os.IsNotExist(err):
		// Missing path — treat as a "new file" intent (same as vim does).
		// The Tab buffer starts empty and is written to disk on first save.
		dir := filepath.Dir(target)
		if dir == "" {
			dir = "."
		}
		return cliResult{Action: actionEdit, RootDir: dir, OpenFile: target}
	default:
		// Real IO error (permissions, EIO, etc.) — surface it instead of
		// silently swallowing it into a "directory not found" later.
		return cliResult{Err: err}
	}
}

// printHelp writes a short usage block to stdout. Kept brief on purpose:
// the editor is itself the help — once running, the ≡ menu lists every
// action.
func printHelp() {
	fmt.Println(`herdr-edit — opinionated mouse-first terminal code editor.

Usage:
  herdr-edit                     Open the current directory.
  herdr-edit <directory>         Open a project directory.
  herdr-edit <file>              Open a file (its parent becomes the project root).
  herdr-edit --open-at F:L[:C]   Ask a RUNNING editor to jump to that location.
  herdr-edit --debug ACTION      Drive a RUNNING editor's debugger. ACTION is one of
                                start, continue, next, stepIn, stepOut, pause, stop,
                                toggle-breakpoint FILE:LINE, or test FILE::NODE.
  herdr-edit --debug start [FILE[:LINE]] [--config NAME]
                                Start debugging FILE (default: the file on screen).
                                --config NAME runs that .vscode/launch.json
                                configuration without opening the picker.
  herdr-edit --debug evaluate --expr E [--frame N] [--context hover|watch|repl]
                     [--allow-side-effects] [--instance ID]
                                Evaluate E in the RUNNING editor's paused session
                                and print the visualization JSON
                                (docs/viz-schema-v1.json). watch and repl can run
                                code, so they need --allow-side-effects. With
                                several editors debugging, --instance picks one;
                                without it the command lists them and refuses.
  herdr-edit --debug frames [--instance ID]
                                Print the paused frames as JSON.
  herdr-edit --capabilities      Print what this build supports, as one JSON object.
  herdr-edit --version           Print the version and exit.
  herdr-edit --help              Print this help and exit.

Exit codes:
  0  done. For --open-at and --debug requests: the request was QUEUED while at
     least one running editor was registered. It is not a confirmation that the
     file opened; each editor claims only paths inside its own root.
  1  failed (bad arguments, or the request could not be written)
  3  the request was written but no running editor was registered at that
     instant. An --open-at is picked up by the next editor started on this
     machine; a --debug request is NOT (an editor ignores debug requests older
     than itself), so start the editor and resend

Once running, click ≡ (top-left), right-click anywhere, or double-tap Esc
for the action menu. See https://github.com/vonzelle-vzt/herdr-edit for
hotkeys and the full feature list.`)
}

// capabilities is the --capabilities document. A struct, not a map, so the key
// order is stable for anyone diffing the output.
type capabilities struct {
	CapabilitiesSchema int      `json:"capabilitiesSchema"`
	Version            string   `json:"version"`
	Verbs              []string `json:"verbs"`
	OpenAt             bool     `json:"openAt"`
	StartFile          bool     `json:"startFile"`
	StartConfig        bool     `json:"startConfig"`
	DebugSessionSchema int      `json:"debugSessionSchema"`
	VizSchema          int      `json:"vizSchema"`
	LiveEditors        int      `json:"liveEditors"`
}

// currentCapabilities reports what this binary supports. The verb list is
// derived from state.DebugActions(), never restated, so it cannot drift from
// what --debug actually accepts.
func currentCapabilities() capabilities {
	return capabilities{
		CapabilitiesSchema: capabilitiesSchema,
		Version:            version.Version,
		Verbs:              state.DebugActions(),
		OpenAt:             true,
		StartFile:          true,
		StartConfig:        true,
		DebugSessionSchema: debugSessionSchema,
		VizSchema:          vizSchema,
		LiveEditors:        len(state.LiveEditors()),
	}
}

// printCapabilities writes the capabilities JSON object, one line, to w.
func printCapabilities(w io.Writer) error {
	return json.NewEncoder(w).Encode(currentCapabilities())
}

// handoffStatus is the exit status for a request that has just been written:
// 0 when a running editor is registered that can claim it, exitNoEditor (with an
// explanation on errw) when none is. Truthful, because a bare 0 would tell a
// caller the request landed when it is only sitting in a file.
//
// "Can claim it" is the editor's own rule, not a looser one. Requests are a
// broadcast and each editor takes only files inside its root, so for a request
// that names a file the registry is filtered through state.RootContains — the
// same function App.withinRoot calls. Counting any live editor reported success
// for a project-B file while only a project-A editor was running, and the panel
// told the user the file had opened. A request with no file (stop, continue, a
// start with no FILE) is taken by every editor, so any live one counts.
//
// The two request kinds differ in what happens next, and the message must say
// which. An open-request IS picked up by the next editor started (lastOpenSeq
// starts at zero). A debug request is NOT: an editor ignores any debug request
// older than its own start (debugRequestFloor), so a stale "stop" or "start"
// cannot fire into a session nobody asked for.
func handoffStatus(errw io.Writer, kind handoffKind, file string) int {
	editors := state.LiveEditors()
	for _, info := range editors {
		if file == "" || state.RootContains(info.Root, file) {
			return 0
		}
	}
	if len(editors) > 0 {
		fmt.Fprintf(errw, "herdr-edit: %d editor(s) running, none is open on a project containing %s; ", len(editors), file)
		if kind == handoffDebug {
			fmt.Fprintln(errw, "an editor started later will ignore the debug request, so start the editor in that project first and resend")
		} else {
			fmt.Fprintln(errw, "the next editor started in that project picks it up")
		}
		return exitNoEditor
	}
	switch kind {
	case handoffDebug:
		fmt.Fprintln(errw, "herdr-edit: no running editor is registered; the debug request was written but an editor started later ignores it, so start the editor first and resend")
	default:
		fmt.Fprintln(errw, "herdr-edit: request queued, but no running editor is registered (the next editor started on this machine picks it up)")
	}
	return exitNoEditor
}

// quietGitLocks makes every git command this editor runs skip git's optional
// locks, by exporting GIT_OPTIONAL_LOCKS=0 once for the whole process.
//
// The editor polls `git status` every ten seconds, and status opportunistically
// rewrites the index — taking index.lock to do it. In a herdr pane beside an
// agent that is how a background refresh makes the agent's `git commit` fail
// with "index.lock exists". Nothing the editor runs needs that write.
//
// It is process-wide rather than set per command because git is launched from
// three packages (app, filetree, finder), and a per-command helper is a rule the
// next call site can forget; no builder here replaces the child environment, so
// all of them inherit it. A value the user exported themselves is left alone.
func quietGitLocks() {
	if _, set := os.LookupEnv("GIT_OPTIONAL_LOCKS"); set {
		return
	}
	_ = os.Setenv("GIT_OPTIONAL_LOCKS", "0")
}

// handoffKind says which request handoffStatus is reporting on.
type handoffKind int

const (
	handoffOpen  handoffKind = iota // --open-at: replayed by the next editor started
	handoffDebug                    // --debug <verb>: never replayed into a later editor
)

// runDebugQuery sends an evaluate or frames request to the running editor,
// prints the JSON it answers with, and returns the exit status: 0 for a
// document, 1 for a refusal or no answer — so a script can branch on it without
// parsing.
//
// The query goes to ONE editor: the one --instance names, else the only one
// with a debug session. Several without --instance is refused with the list,
// because an expression with side effects must not run in a session the caller
// did not pick.
func runDebugQuery(q state.DebugRequest) int {
	inst, err := state.ChooseDebugInstance(q.Instance)
	if err != nil {
		fmt.Fprintln(os.Stderr, "herdr-edit:", err)
		return 1
	}
	q.Instance = inst.ID
	id, err := state.WriteDebugQuery(q)
	if err != nil {
		fmt.Fprintln(os.Stderr, "herdr-edit:", err)
		return 1
	}
	reply, err := state.AwaitDebugReply(inst.ID, id, state.DebugReplyTimeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "herdr-edit:", err)
		return 1
	}
	fmt.Println(string(reply))
	var doc struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(reply, &doc) == nil && doc.Error != "" {
		return 1
	}
	return 0
}

// main routes to the action resolveArgs picked. Edit is by far the
// common path; the print-and-exit branches stay tiny and side-effect
// free so a sanity script or CI check can call --version without
// initialising a tcell screen.
func main() {
	res := resolveArgs(os.Args[1:])
	if res.Err != nil {
		fmt.Fprintln(os.Stderr, "herdr-edit:", res.Err)
		os.Exit(1)
	}

	switch res.Action {
	case actionVersion:
		fmt.Println("herdr-edit", version.Version, "(fork of cloudmanic/spice-edit)")
		return
	case actionHelp:
		printHelp()
		return
	case actionCapabilities:
		if err := printCapabilities(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "herdr-edit:", err)
			os.Exit(1)
		}
		return
	case actionOpenAt:
		path, line, col := state.SplitLocation(res.OpenFile)
		abs, err := filepath.Abs(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "herdr-edit:", err)
			os.Exit(1)
		}
		if err := state.WriteOpenRequest(abs, line, col); err != nil {
			fmt.Fprintln(os.Stderr, "herdr-edit:", err)
			os.Exit(1)
		}
		os.Exit(handoffStatus(os.Stderr, handoffOpen, abs))
	case actionDebug:
		if res.DebugQuery != nil {
			os.Exit(runDebugQuery(*res.DebugQuery))
		}
		// The location is optional and only toggle-breakpoint uses it, but it
		// goes through the SAME SplitLocation as --open-at rather than a second
		// parser: "file:line" has exactly one correct reading and a panel emits
		// the identical string for both flags.
		var abs string
		line := 0
		if res.OpenFile != "" {
			if res.DebugAction == state.DebugActionTest {
				p, err := filepath.Abs(res.OpenFile)
				if err != nil {
					fmt.Fprintln(os.Stderr, "herdr-edit:", err)
					os.Exit(1)
				}
				abs = p
			} else {
				path, l, _ := state.SplitLocation(res.OpenFile)
				p, err := filepath.Abs(path)
				if err != nil {
					fmt.Fprintln(os.Stderr, "herdr-edit:", err)
					os.Exit(1)
				}
				abs, line = p, l
			}
		}
		var werr error
		if res.DebugAction == state.DebugActionStart {
			werr = state.WriteDebugStart(abs, line, res.DebugConfig)
		} else {
			werr = state.WriteDebugRequest(res.DebugAction, abs, line, res.DebugNode)
		}
		if werr != nil {
			fmt.Fprintln(os.Stderr, "herdr-edit:", werr)
			os.Exit(1)
		}
		os.Exit(handoffStatus(os.Stderr, handoffDebug, abs))
	}

	quietGitLocks()

	// Single-file mode: when the user invoked `spiceedit somefile.md`,
	// skip building the file tree and project file index entirely.
	// They asked for one file — don't pay the CPU to walk the
	// surrounding directory just so we can render a sidebar they
	// didn't ask for. The action-menu sidebar toggle is filtered out
	// in this mode too; see (*App).hasTree.
	var (
		a   *app.App
		err error
	)
	if res.OpenFile != "" {
		a, err = app.NewSingleFile(res.OpenFile)
	} else {
		a, err = app.New(res.RootDir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "spiceedit: failed to start:", err)
		os.Exit(1)
	}
	defer a.Close()

	if err := a.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "herdr-edit:", err)
		os.Exit(1)
	}
}
