// =============================================================================
// File: internal/lsp/registry.go
// Author: Vonzelle Brown
// Created: 2026-07-29
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package lsp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cloudmanic/spice-edit/internal/toolpath"
)

// Manager owns one server per language per project and routes documents to the
// right one.
//
// Servers are started LAZILY, on the first file that needs them. Starting every
// configured server at boot would mean paying for a Python server in a
// TypeScript repo, and a language server is not a cheap process — tsserver
// alone can take a second and a few hundred megabytes. It also means a repo
// with no matching server never spawns anything at all.
type Manager struct {
	root string

	mu      sync.Mutex
	clients map[string]*Client          // language id -> client
	failed  map[string]bool             // do not retry a server that already failed to start
	docs    map[string]*managedDocument // uri -> current open, including during server startup
	stopped bool                        // set by Stop: a launch finishing afterwards must not register

	// OnDiagnostics and OnLog are forwarded from every managed client. Called
	// from background goroutines: the app must marshal to its event loop.
	OnDiagnostics func(uri string, diags []Diagnostic)
	OnLog         func(string)
}

// managedDocument gives each open its own identity so a late startup cannot
// reopen a tab that was closed while the server initialized.
type managedDocument struct {
	client *Client
}

// Server describes how to launch one language server.
type Server struct {
	Name string
	// Argv candidates, tried in order. Several servers ship under more than one
	// name across install methods (vtsls vs typescript-language-server), and the
	// alternative to trying both is asking every user to configure it.
	Argv [][]string
	// Languages this server handles, as LanguageID values.
	Languages []string
}

// DefaultServers is the built-in table. It intentionally covers the languages
// this editor's users actually write and nothing more; anything missing is one
// entry away, and a server that is not installed simply never starts.
var DefaultServers = []Server{
	{
		Name: "typescript",
		Argv: [][]string{
			{"vtsls", "--stdio"},
			{"typescript-language-server", "--stdio"},
		},
		Languages: []string{"typescript", "typescriptreact", "javascript", "javascriptreact"},
	},
	{
		Name:      "python",
		Argv:      [][]string{{"basedpyright-langserver", "--stdio"}, {"pyright-langserver", "--stdio"}},
		Languages: []string{"python"},
	},
	{
		Name:      "gopls",
		Argv:      [][]string{{"gopls"}},
		Languages: []string{"go"},
	},
	{
		Name:      "rust-analyzer",
		Argv:      [][]string{{"rust-analyzer"}},
		Languages: []string{"rust"},
	},
	{
		Name:      "tailwindcss",
		Argv:      [][]string{{"tailwindcss-language-server", "--stdio"}},
		Languages: []string{"css", "scss", "html"},
	},
	{
		Name:      "json",
		Argv:      [][]string{{"vscode-json-language-server", "--stdio"}},
		Languages: []string{"json", "jsonc"},
	},
	{
		Name:      "yaml",
		Argv:      [][]string{{"yaml-language-server", "--stdio"}},
		Languages: []string{"yaml"},
	},
	{
		Name:      "bash",
		Argv:      [][]string{{"bash-language-server", "start"}},
		Languages: []string{"shellscript"},
	},
	{
		Name:      "clangd",
		Argv:      [][]string{{"clangd"}},
		Languages: []string{"c", "cpp"},
	},
}

// NewManager returns a manager rooted at a project directory.
func NewManager(root string) *Manager {
	return &Manager{
		root:    root,
		clients: make(map[string]*Client),
		failed:  make(map[string]bool),
		docs:    make(map[string]*managedDocument),
	}
}

// startClient launches a server. A variable so a test can hold a launch open
// across Manager.Stop and prove the late client is not orphaned.
var startClient = StartWith

// serverFor finds the table entry handling a language.
func serverFor(lang string) (Server, bool) {
	for _, s := range DefaultServers {
		for _, l := range s.Languages {
			if l == lang {
				return s, true
			}
		}
	}
	return Server{}, false
}

// resolve finds the first candidate argv whose binary actually exists.
//
// Also searches the project's own node_modules/.bin, because that is where a JS
// project's pinned server lives — and a repo-local version matching the repo's
// TypeScript is more likely to be right than whatever is installed globally.
func (m *Manager) resolve(s Server) []string {
	for _, argv := range s.Argv {
		if len(argv) == 0 {
			continue
		}
		local := filepath.Join(m.root, "node_modules", ".bin", argv[0])
		if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
			return append([]string{local}, argv[1:]...)
		}
		if p, err := exec.LookPath(argv[0]); err == nil {
			return append([]string{p}, argv[1:]...)
		}
		if p := toolpath.Look(argv[0]); p != "" {
			return append([]string{p}, argv[1:]...)
		}
	}
	return nil
}

// Available reports which configured servers are actually installed. Used by
// the status line and by doctor-style output, so "no diagnostics" can be
// explained rather than just experienced.
func (m *Manager) Available() []string {
	var out []string
	for _, s := range DefaultServers {
		if m.resolve(s) != nil {
			out = append(out, s.Name)
		}
	}
	return out
}

// clientFor returns the running server for a language, starting it if needed.
//
// A server that fails to start is recorded and never retried for the life of
// the editor: retrying on every keystroke against a missing binary would spawn
// processes in a loop, and the answer will not change.
func (m *Manager) clientFor(ctx context.Context, lang string) *Client {
	s, ok := serverFor(lang)
	if !ok {
		return nil
	}

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return nil
	}
	if c, ok := m.clients[s.Name]; ok {
		m.mu.Unlock()
		return c
	}
	if m.failed[s.Name] {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	argv := m.resolve(s)
	if argv == nil {
		m.mu.Lock()
		m.failed[s.Name] = true // not installed; silent, this is the normal case
		m.mu.Unlock()
		return nil
	}

	// The handlers go in through StartWith, not onto c afterwards: the client's
	// read loop is running before this call returns.
	c, err := startClient(ctx, s.Name, argv, URI(m.root), Handlers{OnDiagnostics: m.OnDiagnostics, OnLog: m.OnLog})
	if err != nil {
		m.mu.Lock()
		m.failed[s.Name] = true
		m.mu.Unlock()
		if m.OnLog != nil {
			m.OnLog(err.Error())
		}
		return nil
	}

	m.mu.Lock()
	if m.stopped {
		// Quit raced the launch: nobody would ever stop this server.
		m.mu.Unlock()
		c.Stop()
		return nil
	}
	// Another goroutine may have won the race while we were starting; keep the
	// winner and shut ours down rather than leaking a second server.
	if existing, ok := m.clients[s.Name]; ok {
		m.mu.Unlock()
		c.Stop()
		return existing
	}
	m.clients[s.Name] = c
	m.mu.Unlock()
	return c
}

// DidOpen routes a newly opened document to its server, starting one if this is
// the first file of that language.
func (m *Manager) DidOpen(ctx context.Context, path, text string) {
	if start := m.PrepareDidOpen(path, text); start != nil {
		start(ctx)
	}
}

// PrepareDidOpen registers the document immediately. If the server needs to
// start, it returns the work to run off the UI goroutine. That work reports
// whether the document opened, so the editor can wake and sync edits made
// during initialization.
func (m *Manager) PrepareDidOpen(path, text string) func(context.Context) bool {
	lang := LanguageID(path)
	s, ok := serverFor(lang)
	if !ok {
		return nil
	}
	uri := URI(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.clients[s.Name]
	if m.stopped || (c == nil && m.failed[s.Name]) {
		return nil
	}
	doc := &managedDocument{client: c}
	m.docs[uri] = doc
	if doc.client != nil {
		_ = doc.client.DidOpen(uri, lang, text)
		return nil
	}
	return func(ctx context.Context) bool {
		c := m.clientFor(ctx, lang)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stopped || m.docs[uri] != doc {
			return false
		}
		if c == nil {
			delete(m.docs, uri)
			return false
		}
		doc.client = c
		return c.DidOpen(uri, lang, text) == nil
	}
}

// CanSync reports whether a document has a running server and has been
// queued for opening, so callers can skip serializing unsendable text.
func (m *Manager) CanSync(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	doc := m.docs[URI(path)]
	if doc == nil || doc.client == nil {
		return false
	}
	doc.client.mu.Lock()
	defer doc.client.mu.Unlock()
	return doc.client.documentWriterRunning()
}

// DidChange forwards an edit.
func (m *Manager) DidChange(path, text string) {
	uri := URI(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	if doc := m.docs[uri]; doc != nil && doc.client != nil {
		_ = doc.client.DidChange(uri, text)
	}
}

// DidSave forwards a write, which is when lint-style servers do their work.
func (m *Manager) DidSave(path, text string) {
	uri := URI(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	if doc := m.docs[uri]; doc != nil && doc.client != nil {
		_ = doc.client.DidSave(uri, text)
	}
}

// DidClose stops tracking a document.
func (m *Manager) DidClose(path string) {
	uri := URI(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	if doc := m.docs[uri]; doc != nil && doc.client != nil {
		_ = doc.client.DidClose(uri)
	}
	delete(m.docs, uri)
}

// existing returns the already-running server for a path, without starting one.
// Used by the edit path so typing in a file whose server never started does not
// repeatedly attempt to spawn it.
func (m *Manager) existing(path string) *Client {
	s, ok := serverFor(LanguageID(path))
	if !ok {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clients[s.Name]
}

// Hover asks the server covering path what is at pos.
func (m *Manager) Hover(ctx context.Context, path string, pos Position) (string, error) {
	c := m.existing(path)
	if c == nil {
		return "", nil
	}
	return c.Hover(ctx, URI(path), pos)
}

// Definition resolves go-to-definition for path at pos.
func (m *Manager) Definition(ctx context.Context, path string, pos Position) ([]Location, error) {
	c := m.existing(path)
	if c == nil {
		return nil, nil
	}
	return c.Definition(ctx, URI(path), pos)
}

// Stop shuts every server down. Called on quit; best-effort throughout, since
// a wedged server must never keep the editor from exiting.
// Completion asks the server owning path for completions at pos.
func (m *Manager) Completion(ctx context.Context, path string, pos Position) ([]CompletionItem, error) {
	c := m.existing(path)
	if c == nil {
		return nil, nil
	}
	return c.Completion(ctx, URI(path), pos)
}

// References proxies textDocument/references for path.
func (m *Manager) References(ctx context.Context, path string, pos Position) ([]Location, error) {
	c := m.existing(path)
	if c == nil {
		return nil, nil
	}
	return c.References(ctx, URI(path), pos)
}

// Rename proxies textDocument/rename for path.
func (m *Manager) Rename(ctx context.Context, path string, pos Position, newName string) (map[string][]TextEdit, error) {
	c := m.existing(path)
	if c == nil {
		return nil, nil
	}
	return c.Rename(ctx, URI(path), pos, newName)
}

// DocumentSymbol proxies textDocument/documentSymbol.
func (m *Manager) DocumentSymbol(ctx context.Context, path string) ([]Symbol, error) {
	c := m.existing(path)
	if c == nil {
		return nil, nil
	}
	return c.DocumentSymbol(ctx, URI(path))
}

// SignatureHelp proxies textDocument/signatureHelp.
func (m *Manager) SignatureHelp(ctx context.Context, path string, pos Position) (string, error) {
	c := m.existing(path)
	if c == nil {
		return "", nil
	}
	return c.SignatureHelp(ctx, URI(path), pos)
}

// WorkspaceSymbol searches every RUNNING server for query and merges their
// answers.
//
// 🔴 This is the one Manager method that cannot use clientFor/existing: every
// other request resolves ONE client from a file path, and a workspace search
// has no path to resolve from. Instead it snapshots the clients map (same
// lock-then-copy discipline as Stop, below) and fans the query out to each
// one, because a project can easily have a Go server and a TypeScript server
// both wanting to answer.
//
// Servers that have not started yet (lazy start — see the package doc) are
// simply not in the map and are not queried; this method never starts one.
// Starting a server just to satisfy a symbol search would turn an instant
// picker into a multi-second wait the first time it's used, and the caller
// (menuWorkspaceSymbol) already checks Running() before prompting and tells
// the user to open a file first when nothing is up yet.
func (m *Manager) WorkspaceSymbol(ctx context.Context, query string) ([]Symbol, error) {
	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		clients = append(clients, c)
	}
	m.mu.Unlock()

	var out []Symbol
	var firstErr error
	for _, c := range clients {
		syms, err := c.WorkspaceSymbol(ctx, query)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out = append(out, syms...)
	}
	// Only surface an error when EVERY server failed and there is nothing to
	// show; a partial answer from one server while another timed out is still
	// useful and should not be thrown away.
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// CodeAction proxies textDocument/codeAction.
func (m *Manager) CodeAction(ctx context.Context, path string, rng Range, diags []Diagnostic) ([]CodeAction, error) {
	c := m.existing(path)
	if c == nil {
		return nil, nil
	}
	return c.CodeAction(ctx, URI(path), rng, diags)
}

// Stop prevents new server starts and waits for existing servers to shut down.
func (m *Manager) Stop() {
	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		clients = append(clients, c)
	}
	m.clients = make(map[string]*Client)
	clear(m.docs)
	m.stopped = true
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(c *Client) { defer wg.Done(); c.Stop() }(c)
	}
	wg.Wait()
}

// Running lists the servers currently up, for the status line.
func (m *Manager) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.clients))
	for name := range m.clients {
		out = append(out, name)
	}
	return out
}

// Describe summarises manager state in one line for the status bar, so "why are
// there no squiggles" has a visible answer.
func (m *Manager) Describe() string {
	running := m.Running()
	if len(running) > 0 {
		return "lsp: " + strings.Join(running, ", ")
	}
	if avail := m.Available(); len(avail) > 0 {
		return "lsp: none running (" + strings.Join(avail, ", ") + " installed)"
	}
	return "lsp: no language servers installed"
}
