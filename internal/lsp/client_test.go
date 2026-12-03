// =============================================================================
// File: internal/lsp/client_test.go
// Author: Vonzelle Brown
// Created: 2026-07-29
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The client is tested against a real subprocess speaking real LSP framing,
// using the standard Go trick of re-executing the test binary in a helper mode.
// A hand-rolled in-process fake would skip exactly the parts most likely to be
// wrong — Content-Length framing, the pipe plumbing, and the handshake — and
// those are the parts that decide whether any of this works against tsserver.

const helperEnv = "SPICEEDIT_LSP_FAKE_SERVER"

// fakeServerArgv re-runs this test binary in helper mode.
func fakeServerArgv(mode string) []string {
	return []string{os.Args[0], "-test.run=TestHelperProcess", "--", mode}
}

func withHelper(t *testing.T, mode string) []string {
	t.Helper()
	t.Setenv(helperEnv, mode)
	return fakeServerArgv(mode)
}

// TestHelperProcess is not a real test. It is the fake language server, and it
// only does anything when the environment marker is set.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		return
	}
	runFakeServer(mode)
	os.Exit(0)
}

// runFakeServer speaks just enough LSP to exercise the client.
func runFakeServer(mode string) {
	wedgedAfterInit := false
	literalActions := false
	in := bufio.NewReaderSize(os.Stdin, 64*1024)
	write := func(v interface{}) {
		body, _ := json.Marshal(v)
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(body), body)
	}

	for {
		if mode == "wedged" && wedgedAfterInit {
			// Stop reading stdin entirely: the pipe fills and every writer blocks.
			time.Sleep(time.Minute)
			return
		}
		body, err := readMessage(in)
		if err != nil {
			return
		}
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil {
			continue
		}

		if mode == "record-sync" && strings.HasPrefix(req.Method, "textDocument/did") {
			var p struct {
				TextDocument   versionedTextDocumentIdentifier
				ContentChanges []contentChange
			}
			_ = json.Unmarshal(req.Params, &p)
			var text string
			if len(p.ContentChanges) > 0 {
				text = p.ContentChanges[0].Text
				if len(text) > 64 {
					text = text[:1]
				}
			}
			write(map[string]interface{}{
				"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
				"params": publishDiagnosticsParams{
					URI:         p.TextDocument.URI,
					Diagnostics: []Diagnostic{{Message: fmt.Sprintf("%s:%d:%s", req.Method, p.TextDocument.Version, text)}},
				},
			})
			if req.Method == "textDocument/didOpen" {
				for {
					if _, err := os.Stat(os.Getenv("SPICEEDIT_LSP_READ_GATE")); err == nil {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			continue
		}

		switch req.Method {
		case "initialize":
			if mode == "no-initialize" {
				continue // deliberately never answer, to exercise the timeout
			}
			// Remember whether the client declared codeActionLiteralSupport: a
			// real server answers codeAction with bare Commands when it did not.
			var ip struct {
				Capabilities struct {
					TextDocument struct {
						CodeAction struct {
							Literal json.RawMessage `json:"codeActionLiteralSupport"`
						} `json:"codeAction"`
					} `json:"textDocument"`
				} `json:"capabilities"`
			}
			_ = json.Unmarshal(req.Params, &ip)
			literalActions = len(ip.Capabilities.TextDocument.CodeAction.Literal) > 0
			if mode == "early-diagnostics" {
				// Speak BEFORE answering initialize, the way a server that
				// starts analysing at once does.
				write(map[string]interface{}{
					"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
					"params": map[string]interface{}{"uri": "file:///tmp/early.go", "diagnostics": []interface{}{}},
				})
			}
			write(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"capabilities": map[string]interface{}{}},
			})
			wedgedAfterInit = true

		case "textDocument/codeAction":
			if literalActions {
				write(map[string]interface{}{
					"jsonrpc": "2.0", "id": req.ID,
					"result": []map[string]interface{}{{
						"title": "Literal fix", "kind": "quickfix",
						"edit": map[string]interface{}{"changes": map[string]interface{}{
							"file:///tmp/lit.go": []map[string]interface{}{{
								"range":   map[string]interface{}{"start": map[string]int{"line": 0, "character": 0}, "end": map[string]int{"line": 0, "character": 1}},
								"newText": "x",
							}},
						}},
					}},
				})
			} else {
				write(map[string]interface{}{
					"jsonrpc": "2.0", "id": req.ID,
					"result": []map[string]interface{}{{"title": "Bare command", "command": "do.thing"}},
				})
			}

		case "textDocument/rename":
			// A package rename the way gopls answers one: a text edit plus a
			// file RENAME in documentChanges.
			write(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"documentChanges": []map[string]interface{}{
					{
						"textDocument": map[string]interface{}{"uri": "file:///tmp/pkg/a.go", "version": 1},
						"edits": []map[string]interface{}{{
							"range":   map[string]interface{}{"start": map[string]int{"line": 0, "character": 8}, "end": map[string]int{"line": 0, "character": 11}},
							"newText": "neu",
						}},
					},
					{"kind": "rename", "oldUri": "file:///tmp/pkg", "newUri": "file:///tmp/neu"},
				}},
			})

		case "textDocument/didOpen":
			// Publish one error against whatever was opened, the way a real
			// server does once it has parsed the document.
			var p didOpenParams
			_ = json.Unmarshal(req.Params, &p)
			write(map[string]interface{}{
				"jsonrpc": "2.0",
				"method":  "textDocument/publishDiagnostics",
				"params": publishDiagnosticsParams{
					URI: p.TextDocument.URI,
					Diagnostics: []Diagnostic{{
						Range:    Range{Start: Position{Line: 2, Character: 4}, End: Position{Line: 2, Character: 9}},
						Severity: SeverityError,
						Code:     json.RawMessage(`2304`),
						Source:   "fake",
						Message:  "Cannot find name 'oops'.",
					}},
				},
			})

		case "textDocument/hover":
			write(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"contents": map[string]string{"kind": "markdown", "value": "const x: number"},
				},
			})

		case "textDocument/definition":
			write(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": []map[string]interface{}{{
					"uri":   "file:///defined/here.ts",
					"range": map[string]interface{}{"start": map[string]int{"line": 7, "character": 1}, "end": map[string]int{"line": 7, "character": 5}},
				}},
			})

		case "workspace/symbol":
			if mode == "workspace-symbol-error" {
				write(map[string]interface{}{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]interface{}{"code": -32601, "message": "boom"},
				})
				continue
			}
			write(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": []map[string]interface{}{{
					"name": "FakeHandler",
					"kind": 12,
					"location": map[string]interface{}{
						"uri":   "file:///proj/handler.ts",
						"range": map[string]interface{}{"start": map[string]int{"line": 3, "character": 0}, "end": map[string]int{"line": 3, "character": 11}},
					},
				}},
			})

		case "shutdown":
			write(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": nil})
		case "exit":
			return
		}
	}
}

// TestHandshakeAndDiagnostics is the end-to-end path that matters: start a
// server, open a document, and receive a diagnostic through the callback.
func TestHandshakeAndDiagnostics(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Stop()

	got := make(chan []Diagnostic, 1)
	c.OnDiagnostics = func(uri string, d []Diagnostic) { got <- d }

	if err := c.DidOpen(URI("/proj/app.ts"), "typescript", "let x = oops\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case diags := <-got:
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d", len(diags))
		}
		d := diags[0]
		if d.Severity != SeverityError || d.Range.Start.Line != 2 || d.CodeString() != "2304" {
			t.Fatalf("unexpected diagnostic %+v", d)
		}
		if !strings.Contains(d.Message, "Cannot find name") {
			t.Fatalf("message = %q", d.Message)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no diagnostics published")
	}
}

// TestVersionsAreMonotonic guards a bug whose only symptom is stale squiggles:
// a server that receives a repeated or out-of-order version discards the edit.
func TestVersionsAreMonotonic(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	uri := URI("/proj/a.ts")
	_ = c.DidOpen(uri, "typescript", "one")
	for i := 0; i < 5; i++ {
		if err := c.DidChange(uri, "text"); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	v := c.docs[uri]
	c.mu.Unlock()
	if v != 6 { // 1 from didOpen + 5 changes
		t.Fatalf("version = %d, want 6", v)
	}

	// An unopened document must not invent a version.
	if err := c.DidChange(URI("/never/opened.ts"), "x"); err != nil {
		t.Fatalf("DidChange on unopened doc should be a no-op, got %v", err)
	}
}

// TestHoverAndDefinitionRoundTrip exercises the request/response path rather
// than just the decoders.
func TestHoverAndDefinitionRoundTrip(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	text, err := c.Hover(ctx, URI("/proj/a.ts"), Position{Line: 1, Character: 1})
	if err != nil || text != "const x: number" {
		t.Fatalf("Hover = %q, %v", text, err)
	}

	locs, err := c.Definition(ctx, URI("/proj/a.ts"), Position{Line: 1, Character: 1})
	if err != nil || len(locs) != 1 {
		t.Fatalf("Definition = %+v, %v", locs, err)
	}
	if p := PathFromURI(locs[0].URI); p != "/defined/here.ts" {
		t.Fatalf("definition path = %q", p)
	}
}

// TestClient_WorkspaceSymbol exercises the request/response path for
// workspace/symbol, which — unlike documentSymbol — is a project-wide search
// with no file argument at all.
func TestClient_WorkspaceSymbol(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	syms, err := c.WorkspaceSymbol(ctx, "Handler")
	if err != nil {
		t.Fatalf("WorkspaceSymbol: %v", err)
	}
	if len(syms) != 1 {
		t.Fatalf("got %d symbols, want 1", len(syms))
	}
	if syms[0].Name != "FakeHandler" || syms[0].URI != "file:///proj/handler.ts" || syms[0].Line != 3 {
		t.Errorf("symbol = %+v", syms[0])
	}
}

// TestClient_CodeActionAdvertisesLiteralSupport is the end-to-end proof that the
// initialize request declares codeActionLiteralSupport. The fake server answers
// with an edit-bearing action only when it saw the declaration, and with a bare
// Command otherwise, as real servers do: so without the declaration this lists a
// single unavailable "Bare command" and the assertion on the literal fails.
func TestClient_CodeActionAdvertisesLiteralSupport(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	acts, err := c.CodeAction(ctx, "file:///tmp/lit.go", Range{}, nil)
	if err != nil {
		t.Fatalf("CodeAction: %v", err)
	}
	if len(acts) != 1 || acts[0].Title != "Literal fix" || acts[0].Unavailable != "" {
		t.Fatalf("client did not advertise codeActionLiteralSupport; got %+v", acts)
	}
	if len(acts[0].Edits["/tmp/lit.go"]) != 1 {
		t.Errorf("edit not decoded: %+v", acts[0].Edits)
	}
}

// TestClient_RenameRefusesAFileOperation pins all-or-nothing for rename. A
// package rename arrives as text edits PLUS a file rename. Applying only the
// text left the project half-renamed and failing to build, with no message,
// because the decoder's unsupported-operation report was thrown away.
func TestClient_RenameRefusesAFileOperation(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	edits, err := c.Rename(ctx, "file:///tmp/pkg/a.go", Position{Line: 0, Character: 9}, "neu")
	if err == nil {
		t.Fatalf("a rename carrying a file move was accepted: %+v", edits)
	}
	if len(edits) != 0 {
		t.Errorf("edits returned alongside the refusal: %+v", edits)
	}
	if !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("error does not say nothing changed: %v", err)
	}
}

// TestMissingBinaryFailsFast is the ordinary case for most users: a server that
// is simply not installed must return an error promptly, never hang the editor.
func TestMissingBinaryFailsFast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := Start(ctx, "nope", []string{"definitely-not-a-real-language-server-xyz"}, "file:///tmp")
	if err == nil {
		t.Fatal("expected an error for a missing binary")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %v; a missing binary must fail fast", time.Since(start))
	}
}

// TestUnresponsiveServerTimesOut covers the other half: a server that starts but
// never answers initialize must not wedge startup forever.
func TestUnresponsiveServerTimesOut(t *testing.T) {
	argv := withHelper(t, "no-initialize")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := Start(ctx, "silent", argv, "file:///tmp")
	if err == nil {
		t.Fatal("expected initialize to time out")
	}
}

// TestReadMessageFraming pins the wire format directly, including the header
// case-insensitivity servers vary on and the unrecoverable missing-length case.
func TestReadMessageFraming(t *testing.T) {
	body := `{"jsonrpc":"2.0"}`
	in := bufio.NewReader(strings.NewReader(
		"Content-Length: " + fmt.Sprint(len(body)) + "\r\nContent-Type: application/vscode-jsonrpc\r\n\r\n" + body))
	got, err := readMessage(in)
	if err != nil || string(got) != body {
		t.Fatalf("readMessage = %q, %v", got, err)
	}

	lower := bufio.NewReader(strings.NewReader("content-length: 2\r\n\r\n{}"))
	if got, err := readMessage(lower); err != nil || string(got) != "{}" {
		t.Fatalf("lowercase header: %q, %v", got, err)
	}

	// Without a length there is no way to find the next message, so this must be
	// an error rather than a silent resync attempt.
	if _, err := readMessage(bufio.NewReader(strings.NewReader("X: 1\r\n\r\n{}"))); err == nil {
		t.Fatal("expected an error when Content-Length is absent")
	}
}

// TestStopIsIdempotent matters because quit paths call it more than once.
func TestStopIsIdempotent(t *testing.T) {
	argv := withHelper(t, "ok")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c.Stop()
	c.Stop() // must not panic or block
}

// TestStopReturnsBoundedWhenServerStopsReading pins the shutdown bound: a server
// that stops draining stdin leaves a writer blocked inside write, which used to
// hold the client mutex and make Stop (and so quitting the editor) hang forever.
func TestStopReturnsBoundedWhenServerStopsReading(t *testing.T) {
	argv := withHelper(t, "wedged")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", argv, URI(t.TempDir()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Overfill the pipe so a write blocks mid-frame.
	big := strings.Repeat("x", 4<<20)
	if err := c.DidOpen(URI("/p/a.ts"), "typescript", big); err != nil {
		t.Fatal(err)
	}
	waitForDocumentWrite(t, c)

	done := make(chan struct{})
	go func() { c.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("Client.Stop did not return within 4s against a server that stopped reading")
	}
	select {
	case <-c.writeDone:
	default:
		t.Fatal("document writer still running after Stop")
	}
	select {
	case <-c.readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("readLoop still running after Stop")
	}
}

// TestStartWithDeliversWhatTheServerSaysDuringTheHandshake pins the fix for
// handlers being assigned after Start returned: the read loop was already
// running, so the assignment raced it (the race detector caught this in CI)
// and a notification sent before the initialize answer reached a nil handler.
func TestStartWithDeliversWhatTheServerSaysDuringTheHandshake(t *testing.T) {
	argv := withHelper(t, "early-diagnostics")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	got := make(chan string, 1)
	c, err := StartWith(ctx, "fake", argv, URI(t.TempDir()), Handlers{
		OnDiagnostics: func(uri string, _ []Diagnostic) {
			select {
			case got <- uri:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("StartWith: %v", err)
	}
	t.Cleanup(c.Stop)

	select {
	case uri := <-got:
		if uri != "file:///tmp/early.go" {
			t.Fatalf("diagnostics for %q, want the early notification", uri)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a notification sent before the initialize answer was dropped")
	}
}

// TestWedgedDidChangeReturnsPromptly proves a full stdin pipe cannot hold the caller.
func TestWedgedDidChangeReturnsPromptly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake", withHelper(t, "wedged"), URI(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	uri := URI("/p/a.ts")
	if err := c.DidOpen(uri, "typescript", "initial"); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("x", 4<<20)
	sent := make(chan error, 1)
	go func() { sent <- c.DidChange(uri, text) }()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("DidChange blocked on the server pipe")
	}
}

// TestDocumentSyncWireOrder exercises coalescing while stdin is full and
// verifies that save and close keep their place on the wire.
func TestDocumentSyncWireOrder(t *testing.T) {
	root := t.TempDir()
	gate := filepath.Join(root, "resume")
	t.Setenv("SPICEEDIT_LSP_READ_GATE", gate)
	got := make(chan string, 32)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := StartWith(ctx, "fake", withHelper(t, "record-sync"), URI(root), Handlers{
		OnDiagnostics: func(_ string, ds []Diagnostic) { got <- ds[0].Message },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	uri := URI(filepath.Join(root, "a.ts"))
	if err := c.DidOpen(uri, "typescript", "initial"); err != nil {
		t.Fatal(err)
	}
	expect := func(want string) {
		t.Helper()
		select {
		case msg := <-got:
			if msg != want {
				t.Fatalf("wire message = %q, want %q", msg, want)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("no wire message, want %q", want)
		}
	}
	expect("textDocument/didOpen:1:")

	// The gate holds the server after didOpen. Wait until the oversized
	// frame has taken the stdin lock before queuing the burst behind it.
	go c.DidChange(uri, strings.Repeat("x", 1<<20))
	waitForDocumentWrite(t, c)

	queued := make(chan struct{})
	go func() {
		defer close(queued)
		for i := 1; i <= 10; i++ {
			_ = c.DidChange(uri, fmt.Sprint(i))
		}
		_ = c.DidSave(uri, "10")
		_ = c.DidChange(uri, "after save")
		_ = c.DidClose(uri)
		_ = c.DidOpen(uri, "typescript", "reopened")
	}()
	select {
	case <-queued:
	case <-time.After(time.Second):
		t.Fatal("could not queue notifications behind the in-flight frame")
	}
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}

	expect("textDocument/didChange:2:x")
	expect("textDocument/didChange:12:10")
	expect("textDocument/didSave:0:")
	expect("textDocument/didChange:13:after save")
	expect("textDocument/didClose:0:")
	expect("textDocument/didOpen:14:")
}

// waitForDocumentWrite observes an in-flight frame after the fake server has
// stopped reading, so the next test step runs while that frame is blocked.
func waitForDocumentWrite(t *testing.T, c *Client) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for c.wmu.TryLock() {
		c.wmu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("first change never reached the stdin write")
		}
		time.Sleep(time.Millisecond)
	}

}
