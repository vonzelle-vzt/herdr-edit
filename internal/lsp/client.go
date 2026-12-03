// =============================================================================
// File: internal/lsp/client.go
// Author: Vonzelle Brown
// Created: 2026-07-29
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package lsp

import (
	"bufio"
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client is one language server, spoken to over its stdin/stdout.
//
// The editor is single-threaded around a tcell event loop, so the rule here is
// that nothing in this package ever blocks that loop. Requests are issued from
// a background goroutine and answers arrive through a callback the app turns
// into a tcell event; a server that hangs, crashes, or was never installed
// costs the user nothing but the absence of squiggles.
type Client struct {
	name string
	cmd  *exec.Cmd

	stdin  io.WriteCloser
	stdout *bufio.Reader

	mu       sync.Mutex
	wmu      sync.Mutex    // serialises frames on stdin; separate from mu so a blocked write cannot wedge Stop
	readDone chan struct{} // closed when readLoop returns
	nextID   int
	pending  map[int]chan rpcResponse
	docs     map[string]int // open URI -> last assigned version
	closed   bool
	initDone bool

	// The writer owns stdin for document notifications. mu protects their
	// queue and versions together, and is always released before I/O.
	docVersion  int
	docQueue    list.List
	docChanges  map[string]*list.Element
	lastDoc     *documentNotification
	docWake     chan struct{}
	docStop     chan struct{}
	writeDone   chan struct{}
	stopDone    chan struct{}
	queueFailed bool

	// OnDiagnostics is called from a background goroutine whenever the server
	// publishes. The app must not touch UI state here — it should post a tcell
	// event instead, which is the same discipline the tree refresh already uses.
	OnDiagnostics func(uri string, diags []Diagnostic)

	// OnLog receives server stderr and protocol-level complaints. Wired to the
	// status line so a misconfigured server says something instead of silently
	// doing nothing — the single most common way an LSP setup "does not work".
	OnLog func(string)
}

type rpcRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      *int        `json:"id,omitempty"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Error keeps the server's error code and message together for callers.
func (e *rpcError) Error() string { return fmt.Sprintf("lsp error %d: %s", e.Code, e.Message) }

// Handlers are the callbacks a client reports through. They are passed to
// StartWith rather than assigned to the returned Client because the read loop
// is already running by the time a caller holds the Client: assigning the
// fields afterwards is a data race with that goroutine, and anything the
// server said during the handshake — stderr, an early publishDiagnostics — went
// to a nil handler and was lost.
type Handlers struct {
	OnDiagnostics func(uri string, diags []Diagnostic)
	OnLog         func(string)
}

// Start launches a server with no handlers and completes the initialize
// handshake. Callers that want diagnostics or logs use StartWith.
func Start(ctx context.Context, name string, argv []string, rootURI string) (*Client, error) {
	return StartWith(ctx, name, argv, rootURI, Handlers{})
}

// StartWith launches a server and completes the initialize handshake, with h
// installed before the first byte is read from the server.
//
// The handshake is synchronous with a timeout because everything else depends
// on it, and a server that never answers initialize is broken in a way we want
// to report immediately rather than discover later through missing diagnostics.
func StartWith(ctx context.Context, name string, argv []string, rootURI string, h Handlers) (*Client, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("%s: no command configured", name)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	c := &Client{
		name:    name,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewReaderSize(stdout, 64*1024),
		pending: make(map[int]chan rpcResponse),
		docs:    make(map[string]int),

		readDone:   make(chan struct{}),
		docChanges: make(map[string]*list.Element),
		docWake:    make(chan struct{}, 1),
		docStop:    make(chan struct{}),
		writeDone:  make(chan struct{}),
		stopDone:   make(chan struct{}),

		OnDiagnostics: h.OnDiagnostics,
		OnLog:         h.OnLog,
	}

	go c.writeDocuments()
	go c.readLoop()
	go c.drainStderr(stderr)

	if err := c.initialize(ctx, rootURI); err != nil {
		c.Stop()
		return nil, err
	}
	return c, nil
}

// documentNotification holds an unencoded frame and signals requests when it
// has been written.
type documentNotification struct {
	uri    string
	method string
	params interface{}
	done   chan struct{}
}

// A server can stall across arbitrarily many saves, closes and reopens. Those
// are ordering barriers, so cap the whole backlog as well as coalescing edits
// between barriers. At the cap, disconnect instead of dropping part of the
// document history and leaving a server with incorrect state.
const maxDocumentNotifications = 128

// Name is the server's configured name, used in status messages.
func (c *Client) Name() string { return c.name }

// initialize performs the required handshake and declares what we support.
//
// We advertise only what we actually implement. Claiming a capability we do not
// honour makes servers send work we ignore, and in the case of dynamic
// registration makes them wait on a reply that never comes.
func (c *Client) initialize(ctx context.Context, rootURI string) error {
	params := map[string]interface{}{
		"processId": nil,
		"rootUri":   rootURI,
		"workspaceFolders": []map[string]string{
			{"uri": rootURI, "name": "root"},
		},
		"capabilities": map[string]interface{}{
			"textDocument": map[string]interface{}{
				"synchronization": map[string]interface{}{
					"didSave":  true,
					"willSave": false,
				},
				"publishDiagnostics": map[string]interface{}{
					"relatedInformation": false,
				},
				"hover": map[string]interface{}{
					"contentFormat": []string{"plaintext", "markdown"},
				},
				"definition":     map[string]interface{}{},
				"references":     map[string]interface{}{},
				"documentSymbol": map[string]interface{}{"hierarchicalDocumentSymbolSupport": true},
				"signatureHelp":  map[string]interface{}{},
				"codeAction": map[string]interface{}{
					// Without codeActionLiteralSupport a server may only answer with
					// bare Commands, which we cannot run. Declaring it is what makes
					// servers send CodeAction literals carrying an `edit`.
					"codeActionLiteralSupport": map[string]interface{}{
						"codeActionKind": map[string]interface{}{
							"valueSet": []string{
								"", "quickfix", "refactor", "refactor.extract",
								"refactor.inline", "refactor.rewrite", "source",
								"source.organizeImports", "source.fixAll",
							},
						},
					},
					// An action the server cannot offer right now arrives with a
					// reason instead of being withheld; we show it as unavailable.
					"disabledSupport": true,
				},
				"rename": map[string]interface{}{
					// A WorkspaceEdit is decoded in both wire shapes (`changes` and
					// `documentChanges`), but file create/rename/delete operations
					// and versioned edits are not applied, and prepareRename is not
					// implemented.
					"prepareSupport": false,
				},
				"completion": map[string]interface{}{
					"completionItem": map[string]interface{}{
						// Plain text only: this editor has no snippet engine, and
						// advertising snippetSupport makes servers return
						// placeholder syntax like ${1:name} that we would then
						// insert literally.
						"snippetSupport": false,
					},
				},
			},
			// workspace/symbol has no textDocument scope at all — it searches the
			// whole project, not a document — so it advertises under a sibling
			// "workspace" key rather than inside "textDocument" above. Live
			// testing against gopls shows it answers workspace/symbol whether or
			// not this is declared (server capabilities, not client ones, gate
			// whether a method exists at all) — it's declared anyway because
			// advertising only what we actually understand is the rule this file
			// follows everywhere else, and a pickier server may yet care.
			"workspace": map[string]interface{}{
				"symbol": map[string]interface{}{},
			},
		},
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if _, err := c.call(ctx, "initialize", params); err != nil {
		return fmt.Errorf("%s: initialize: %w", c.name, err)
	}
	if err := c.notify("initialized", map[string]interface{}{}); err != nil {
		return err
	}
	c.mu.Lock()
	c.initDone = true
	c.mu.Unlock()
	return nil
}

// Bounds on Client.Stop. A language server that will not exit must never keep
// the editor from quitting, so every phase is time-limited.
const (
	stopShutdownWait = 1500 * time.Millisecond
	stopExitWait     = 2 * time.Second
	stopReadWait     = 500 * time.Millisecond
)

// Stop shuts the server down. Best-effort by design: a language server that
// will not exit must never keep the editor from quitting, so we ask politely
// once and then kill.
func (c *Client) Stop() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		<-c.stopDone
		return
	}
	c.closed = true
	close(c.docStop)
	c.mu.Unlock()
	defer close(c.stopDone)

	// shutdown/exit run on their own goroutine because write blocks while a
	// wedged server's stdin pipe is full, and ctx only bounds the wait for the
	// reply, not the write. Killing the server and closing stdin releases a
	// stuck write, even if a descendant inherited the read end of the pipe.
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		<-c.writeDone // drain queued document notifications before graceful shutdown
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = c.call(ctx, "shutdown", nil)
		_ = c.notify("exit", nil)
	}()
	select {
	case <-sent:
	case <-time.After(stopShutdownWait):
		_ = c.cmd.Process.Kill()
		_ = c.stdin.Close()
	}

	done := make(chan struct{})
	go func() { _ = c.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(stopExitWait):
		_ = c.cmd.Process.Kill()
	}
	_ = c.stdin.Close()
	<-done
	<-c.writeDone
	<-sent

	// readLoop ends when the process's stdout closes; give it a moment so Stop
	// returning means the client's goroutines are gone, but never wait forever.
	select {
	case <-c.readDone:
	case <-time.After(stopReadWait):
	}
}

// DidOpen tells the server about a document. Diagnostics for a file generally
// do not arrive until it has been opened, so this is what actually starts the
// flow.
func (c *Client) DidOpen(uri, languageID, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.docChanges, uri)
	c.docVersion++
	c.docs[uri] = c.docVersion
	return c.queueDocument(uri, "textDocument/didOpen", didOpenParams{
		TextDocument: textDocumentItem{URI: uri, LanguageID: languageID, Version: c.docVersion, Text: text},
	})
}

// DidChange queues the full new text of a document.
//
// Version numbers are monotonic per document and assigned here rather than by
// the caller, because a caller that reuses one makes the server discard the
// edit — and the symptom is stale squiggles, which reads as "the LSP is
// broken" rather than "we sent a bad version". Full sync permits gaps when a
// queued change is replaced.
func (c *Client) DidChange(uri, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.docs[uri]; !ok {
		return nil // never opened; nothing to update
	}
	c.docVersion++
	c.docs[uri] = c.docVersion
	return c.queueDocument(uri, "textDocument/didChange", didChangeParams{
		TextDocument:   versionedTextDocumentIdentifier{URI: uri, Version: c.docVersion},
		ContentChanges: []contentChange{{Text: text}},
	})
}

// DidSave notifies the server a document was written to disk. Some servers
// (eslint, and anything that shells out to a linter) only run their full
// analysis on save.
func (c *Client) DidSave(uri, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.docChanges, uri)
	return c.queueDocument(uri, "textDocument/didSave", didSaveParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Text:         text,
	})
}

// DidClose stops tracking a document.
func (c *Client) DidClose(uri string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.docs, uri)
	delete(c.docChanges, uri)
	return c.queueDocument(uri, "textDocument/didClose", didCloseParams{
		TextDocument: textDocumentIdentifier{URI: uri},
	})
}

// queueDocument appends a frame or replaces the latest pending change for
// this URI. The caller holds mu. A replacement moves to the tail so surviving
// notifications retain their order even when several documents are edited.
func (c *Client) queueDocument(uri, method string, params interface{}) error {
	if !c.documentWriterRunning() {
		return fmt.Errorf("%s: document writer closed", c.name)
	}
	if method == "textDocument/didChange" {
		if entry := c.docChanges[uri]; entry != nil {
			frame := entry.Value.(*documentNotification)
			frame.params = params
			c.docQueue.MoveToBack(entry)
			c.lastDoc = frame
			return nil
		}
	}
	if c.docQueue.Len() >= maxDocumentNotifications {
		c.queueFailed = true
		err := fmt.Errorf("document sync backlog exceeded %d notifications", maxDocumentNotifications)
		go func() {
			c.Stop()
			c.log(err.Error())
		}()
		return err
	}
	frame := &documentNotification{uri: uri, method: method, params: params, done: make(chan struct{})}
	entry := c.docQueue.PushBack(frame)
	if method == "textDocument/didChange" {
		c.docChanges[uri] = entry
	}
	c.lastDoc = frame
	select {
	case c.docWake <- struct{}{}:
	default:
	}
	return nil
}

// documentWriterRunning checks the connection while the caller holds mu.
func (c *Client) documentWriterRunning() bool {
	select {
	case <-c.readDone:
		return false
	default:
		return !c.closed && !c.queueFailed
	}
}

// writeDocuments drains the document queue with no queue lock held during
// encoding or I/O, so submitting a change never waits for the server.
func (c *Client) writeDocuments() {
	defer close(c.writeDone)
	defer func() {
		c.mu.Lock()
		c.queueFailed = true
		c.docQueue.Init()
		clear(c.docChanges)
		c.lastDoc = nil
		c.mu.Unlock()
	}()
	for {
		c.mu.Lock()
		entry := c.docQueue.Front()
		if c.queueFailed || (c.closed && entry == nil) {
			c.mu.Unlock()
			return
		}
		select {
		case <-c.readDone:
			c.mu.Unlock()
			return
		default:
		}
		if entry == nil {
			c.mu.Unlock()
			select {
			case <-c.docWake:
				continue
			case <-c.docStop:
				continue
			case <-c.readDone:
				return
			}
		}
		frame := c.docQueue.Remove(entry).(*documentNotification)
		if c.docChanges[frame.uri] == entry {
			delete(c.docChanges, frame.uri)
		}
		c.mu.Unlock()

		err := c.notify(frame.method, frame.params)
		c.mu.Lock()
		close(frame.done)
		if c.lastDoc == frame {
			c.lastDoc = nil
		}
		stopping := c.closed
		c.mu.Unlock()
		if err != nil {
			if !stopping {
				c.log("document sync: " + err.Error())
			}
			return
		}
	}
}

// Hover asks what is under the cursor. Returns "" when the server has nothing
// to say, which is an ordinary answer rather than an error.
func (c *Client) Hover(ctx context.Context, uri string, pos Position) (string, error) {
	raw, err := c.call(ctx, "textDocument/hover", positionParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Position:     pos,
	})
	if err != nil {
		return "", err
	}
	return hoverText(raw), nil
}

// Definition resolves go-to-definition. Servers may answer with a single
// Location, an array of them, or LocationLinks; all three shapes are unwrapped
// in locations().
func (c *Client) Definition(ctx context.Context, uri string, pos Position) ([]Location, error) {
	raw, err := c.call(ctx, "textDocument/definition", positionParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Position:     pos,
	})
	if err != nil {
		return nil, err
	}
	return locations(raw), nil
}

// Completion asks for completions at pos. Servers answer with either a bare
// array of CompletionItem or a CompletionList wrapping one, and both shapes are
// unwrapped in completionItems().
//
// 🔴 Implementing this request is the easy half. hover and definition sat here
// complete, tested and advertised in initialize with no caller for months, and
// find-and-replace repeated it. Before believing completion works, grep for a
// non-test call site in internal/app.
func (c *Client) Completion(ctx context.Context, uri string, pos Position) ([]CompletionItem, error) {
	raw, err := c.call(ctx, "textDocument/completion", positionParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Position:     pos,
	})
	if err != nil {
		return nil, err
	}
	return completionItems(raw), nil
}

// References finds every use of the symbol at pos, including its declaration.
func (c *Client) References(ctx context.Context, uri string, pos Position) ([]Location, error) {
	raw, err := c.call(ctx, "textDocument/references", referenceParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Position:     pos,
		Context:      referenceContext{IncludeDeclaration: true},
	})
	if err != nil {
		return nil, err
	}
	return locations(raw), nil
}

// Rename asks the server for the edits that rename the symbol at pos.
//
// It returns the edits rather than applying them: the server answers with a
// WorkspaceEdit spanning files that may not be open, and deciding what to do
// about that is the editor's business, not the protocol client's.
func (c *Client) Rename(ctx context.Context, uri string, pos Position, newName string) (map[string][]TextEdit, error) {
	raw, err := c.call(ctx, "textDocument/rename", renameParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Position:     pos,
		NewName:      newName,
	})
	if err != nil {
		return nil, err
	}
	// All or nothing, like code actions. A rename that also moves a file (a Go
	// package rename, a TS module rename) applied without the move leaves the
	// project half-renamed and failing to build, so refuse the whole edit.
	edits, unsupported := decodeWorkspaceEdit(raw)
	if unsupported != "" {
		return nil, fmt.Errorf("the server's rename includes an operation this editor cannot apply (%s); nothing was changed", unsupported)
	}
	return edits, nil
}

// DocumentSymbol lists the symbols declared in a file.
func (c *Client) DocumentSymbol(ctx context.Context, uri string) ([]Symbol, error) {
	raw, err := c.call(ctx, "textDocument/documentSymbol", documentParams{
		TextDocument: textDocumentIdentifier{URI: uri},
	})
	if err != nil {
		return nil, err
	}
	return symbols(raw), nil
}

// WorkspaceSymbol searches the whole project for symbols matching query — the
// request behind workspace-wide "go to symbol" (VS Code's Ctrl+T). Unlike
// documentSymbol, a workspace/symbol result is always the flat
// SymbolInformation/WorkspaceSymbol shape; the spec has no nested variant
// here, so this is the one caller of symbols() that always takes the flat
// branch.
func (c *Client) WorkspaceSymbol(ctx context.Context, query string) ([]Symbol, error) {
	raw, err := c.call(ctx, "workspace/symbol", map[string]string{"query": query})
	if err != nil {
		return nil, err
	}
	return symbols(raw), nil
}

// SignatureHelp describes the call the cursor is sitting inside.
func (c *Client) SignatureHelp(ctx context.Context, uri string, pos Position) (string, error) {
	raw, err := c.call(ctx, "textDocument/signatureHelp", positionParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Position:     pos,
	})
	if err != nil {
		return "", err
	}
	return signatureText(raw), nil
}

// CodeAction lists the fixes and refactors offered at pos.
//
// Only the diagnostics that actually cover pos are sent as context. Servers use
// that list to decide which quick fixes apply, so sending everything in the file
// offers fixes for problems elsewhere, and sending none often yields an empty
// list from servers that key their fixes off a diagnostic.
func (c *Client) CodeAction(ctx context.Context, uri string, rng Range, diags []Diagnostic) ([]CodeAction, error) {
	raw, err := c.call(ctx, "textDocument/codeAction", codeActionParams{
		TextDocument: textDocumentIdentifier{URI: uri},
		Range:        rng,
		Context:      codeActionContext{Diagnostics: diags},
	})
	if err != nil {
		return nil, err
	}
	return codeActions(raw), nil
}

// call issues a request and waits for its response or the context deadline.
func (c *Client) call(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	c.mu.Lock()
	var priorDocumentWrite <-chan struct{}
	if c.lastDoc != nil {
		priorDocumentWrite = c.lastDoc.done
	}
	if c.closed && method != "shutdown" && method != "exit" {
		c.mu.Unlock()
		return nil, fmt.Errorf("%s: client closed", c.name)
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	// Requests keep their direct transport path, but must see document
	// notifications that were already queued when the request started.
	if priorDocumentWrite != nil && method != "shutdown" {
		select {
		case <-priorDocumentWrite:
		case <-c.writeDone:
			return nil, fmt.Errorf("%s: document writer closed", c.name)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := c.write(rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		// A slow server must not wedge a request forever. The pending entry is
		// removed by the defer, so a late reply is simply dropped.
		return nil, ctx.Err()
	}
}

// notify sends a request with no id, which the protocol defines as fire and
// forget — there will be no reply and none is expected.
func (c *Client) notify(method string, params interface{}) error {
	return c.write(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

// write frames one message with the Content-Length header the protocol requires.
func (c *Client) write(req rpcRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = c.stdin.Write(body)
	return err
}

// readLoop demultiplexes everything the server sends: replies go to whoever is
// waiting, notifications are dispatched.
func (c *Client) readLoop() {
	if c.readDone != nil {
		defer close(c.readDone)
	}
	for {
		body, err := readMessage(c.stdout)
		if err != nil {
			c.failPending(err)
			return
		}
		var resp rpcResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			c.log("malformed message: " + err.Error())
			continue
		}

		// A message carrying a method is server-initiated. One carrying only an
		// id is the answer to something we asked.
		if resp.Method != "" {
			c.dispatch(resp)
			continue
		}
		if resp.ID == nil {
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[*resp.ID]
		c.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

// dispatch handles server-initiated traffic. Unknown notifications are ignored
// on purpose — servers send plenty we have no use for, and logging each one
// would turn the status line into noise.
func (c *Client) dispatch(resp rpcResponse) {
	switch resp.Method {
	case "textDocument/publishDiagnostics":
		var p publishDiagnosticsParams
		if err := json.Unmarshal(resp.Params, &p); err != nil {
			return
		}
		if c.OnDiagnostics != nil {
			c.OnDiagnostics(p.URI, p.Diagnostics)
		}
	case "window/showMessage", "window/logMessage":
		var p struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(resp.Params, &p); err == nil && p.Type <= 2 && p.Message != "" {
			c.log(p.Message) // only Error(1) and Warning(2); Info and Log are chatter
		}
	case "window/workDoneProgress/create", "client/registerCapability",
		"client/unregisterCapability", "workspace/configuration":
		// These are REQUESTS, not notifications: the server blocks waiting for a
		// reply. Answering with an empty result keeps servers that use them from
		// stalling. workspace/configuration wants an array, one entry per item.
		if resp.ID != nil {
			result := interface{}(map[string]interface{}{})
			if resp.Method == "workspace/configuration" {
				result = []interface{}{map[string]interface{}{}}
			}
			_ = c.writeResult(*resp.ID, result)
		}
	}
}

// writeResult answers a server-initiated request.
func (c *Client) writeResult(id int, result interface{}) error {
	body, err := json.Marshal(struct {
		JSONRPC string      `json:"jsonrpc"`
		ID      int         `json:"id"`
		Result  interface{} `json:"result"`
	}{"2.0", id, result})
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = c.stdin.Write(body)
	return err
}

// failPending unblocks every waiting caller when the connection dies, so a
// crashed server surfaces as an error instead of a hang.
func (c *Client) failPending(err error) {
	c.mu.Lock()
	pending := c.pending
	c.pending = make(map[int]chan rpcResponse)
	closed := c.closed
	c.mu.Unlock()

	for id, ch := range pending {
		ch <- rpcResponse{ID: &id, Error: &rpcError{Code: -1, Message: err.Error()}}
	}
	if !closed && err != io.EOF {
		c.log("connection lost: " + err.Error())
	}
}

// drainStderr keeps the server's stderr from filling its pipe buffer, which
// would block the server itself. Only the first few lines are surfaced: a
// server that is unhappy tends to be unhappy repeatedly.
func (c *Client) drainStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	shown := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if shown < 3 {
			c.log(line)
			shown++
		}
	}
}

// log prefixes the server name so callers can identify which process reported a message.
func (c *Client) log(msg string) {
	if c.OnLog != nil {
		c.OnLog(c.name + ": " + msg)
	}
}

// readMessage reads one Content-Length framed message.
//
// Header parsing is lenient about everything except Content-Length, because
// that is the only field we need and servers differ on the rest. A missing or
// unparseable length is fatal to the stream: without it there is no way to know
// where the next message begins, so resyncing is not possible.
func readMessage(r *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break // end of headers
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			key := strings.ToLower(strings.TrimSpace(line[:idx]))
			if key == "content-length" {
				n, err := strconv.Atoi(strings.TrimSpace(line[idx+1:]))
				if err != nil {
					return nil, fmt.Errorf("bad Content-Length %q", line)
				}
				length = n
			}
		}
	}
	if length < 0 {
		return nil, fmt.Errorf("message without Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}
