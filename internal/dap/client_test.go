// =============================================================================
// File: internal/dap/client_test.go
// Author: Vonzelle Brown
// Created: 2026-07-31
// Copyright: 2026 Vonzelle Brown. All rights reserved.
// =============================================================================

package dap

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// testTimeout bounds every fake-adapter exchange. These tests talk to an
// in-memory pipe, so anything approaching this is a hang, not slowness.
const testTimeout = 5 * time.Second

// fakeAdapter is the adapter half of a net.Pipe, with just enough framing to
// stand in for a real one. It exists so the ORDER of messages can be dictated
// exactly — which is the only way to test a hazard whose whole nature is that a
// real adapter may or may not exhibit it on any given run.
type fakeAdapter struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
	seq  int
}

// newFakePair wires a Client to a fakeAdapter over an in-memory pipe. The
// client goes through StartConn, which is the same code path StartCommand ends
// up in — a test that exercised a different one would prove nothing.
func newFakePair(t *testing.T, h Handlers) (*Client, *fakeAdapter) {
	t.Helper()
	clientEnd, adapterEnd := net.Pipe()
	_ = adapterEnd.SetDeadline(time.Now().Add(testTimeout))

	c := StartConn("fake", clientEnd, h)
	f := &fakeAdapter{t: t, conn: adapterEnd, r: bufio.NewReader(adapterEnd)}
	t.Cleanup(func() {
		adapterEnd.Close()
		clientEnd.Close()
	})
	return c, f
}

// stopFake shuts a test client down promptly.
//
// Closing the adapter end FIRST is the point: Stop sends a polite disconnect
// and waits disconnectTimeout for an answer, and a fake that is no longer
// reading would make every test pay that wait. With the peer closed the write
// fails at once and Stop takes the fast path — while still exercising the real
// Stop, which is what a test wants to cover.
func stopFake(c *Client, f *fakeAdapter) {
	f.conn.Close()
	c.Stop()
}

// readRequest reads one framed request from the client.
func (f *fakeAdapter) readRequest() Request {
	f.t.Helper()
	body, err := readMessage(f.r)
	if err != nil {
		f.t.Fatalf("fake adapter read: %v", err)
	}
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Fatalf("fake adapter decode: %v", err)
	}
	return req
}

// write frames and sends one message.
func (f *fakeAdapter) write(v interface{}) {
	f.t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		f.t.Fatalf("fake adapter marshal: %v", err)
	}
	if _, err := f.conn.Write([]byte("Content-Length: " + itoa(len(body)) + "\r\n\r\n")); err != nil {
		f.t.Fatalf("fake adapter write header: %v", err)
	}
	if _, err := f.conn.Write(body); err != nil {
		f.t.Fatalf("fake adapter write body: %v", err)
	}
}

// respond answers a request successfully with the given body.
func (f *fakeAdapter) respond(req Request, body interface{}) {
	f.t.Helper()
	f.seq++
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatalf("fake adapter body: %v", err)
	}
	f.write(Response{
		Seq: f.seq, Type: TypeResponse, RequestSeq: req.Seq,
		Success: true, Command: req.Command, Body: raw,
	})
}

// event sends an adapter event.
func (f *fakeAdapter) event(name string, body interface{}) {
	f.t.Helper()
	f.seq++
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			f.t.Fatalf("fake adapter event body: %v", err)
		}
		raw = b
	}
	f.write(Event{Seq: f.seq, Type: TypeEvent, Event: name, Body: raw})
}

// itoa keeps the fake's framing free of an fmt import, matching how small the
// real writer is.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// collector accumulates events delivered through Handlers.OnEvent from the read
// goroutine, so assertions can be made on the main one without a data race.
type collector struct {
	mu     sync.Mutex
	events []Event
	logs   []string
}

// handlers returns the Handlers wired to this collector.
func (c *collector) handlers() Handlers {
	return Handlers{
		OnEvent: func(_ *Client, e Event) {
			c.mu.Lock()
			c.events = append(c.events, e)
			c.mu.Unlock()
		},
		OnLog: func(_ *Client, s string) {
			c.mu.Lock()
			c.logs = append(c.logs, s)
			c.mu.Unlock()
		},
	}
}

// names returns the event names seen so far.
func (c *collector) names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.events))
	for i, e := range c.events {
		out[i] = e.Event
	}
	return out
}

// waitForEventName polls until an event arrives or the deadline passes.
func (c *collector) waitForEventName(t *testing.T, name string) bool {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		for _, n := range c.names() {
			if n == name {
				return true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// TestPendingKeysOnRequestSeqNotSeq is RED against correlating a response with
// its own Seq instead of RequestSeq.
//
// The two are BOTH 1 on a session's first response (measured against delve
// 1.27), so a Seq-keyed client demultiplexes correctly exactly once and then
// every later request times out — which reads as "the adapter is slow". Here
// the two fields deliberately differ AND the answers come back cross-wired, so
// a Seq-keyed client does not merely time out: it hands each caller the OTHER
// one's body, which is the quieter and worse failure.
func TestPendingKeysOnRequestSeqNotSeq(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	type result struct {
		threads []Thread
		frames  []StackFrame
		err     error
	}
	threadsDone := make(chan result, 1)
	stackDone := make(chan result, 1)

	go func() {
		th, err := c.Threads(ctx)
		threadsDone <- result{threads: th, err: err}
	}()
	first := f.readRequest() // threads, seq 1

	go func() {
		fr, err := c.StackTrace(ctx, 1, 0)
		stackDone <- result{frames: fr, err: err}
	}()
	second := f.readRequest() // stackTrace, seq 2

	if first.Command != "threads" || second.Command != "stackTrace" {
		t.Fatalf("fake read %q then %q, want threads then stackTrace", first.Command, second.Command)
	}
	if first.Seq == second.Seq {
		t.Fatalf("both requests used seq %d; they must be distinct", first.Seq)
	}

	// Answer each request with a message whose OWN seq is the other request's
	// seq. Keyed on request_seq this is unambiguous; keyed on seq it is exactly
	// backwards.
	stackBody, _ := json.Marshal(stackTraceBody{StackFrames: []StackFrame{{ID: 1000, Name: "main.add", Line: 7}}})
	f.write(Response{
		Seq: first.Seq, Type: TypeResponse, RequestSeq: second.Seq,
		Success: true, Command: "stackTrace", Body: stackBody,
	})
	threadsBodyRaw, _ := json.Marshal(threadsBody{Threads: []Thread{{ID: 1, Name: "goroutine 1"}}})
	f.write(Response{
		Seq: second.Seq, Type: TypeResponse, RequestSeq: first.Seq,
		Success: true, Command: "threads", Body: threadsBodyRaw,
	})

	tr := <-threadsDone
	if tr.err != nil {
		t.Fatalf("threads: %v (a seq-keyed client never wakes this waiter)", tr.err)
	}
	if len(tr.threads) != 1 || tr.threads[0].Name != "goroutine 1" {
		t.Fatalf("threads got %+v — the waiter woke with the WRONG response body", tr.threads)
	}

	sr := <-stackDone
	if sr.err != nil {
		t.Fatalf("stackTrace: %v", sr.err)
	}
	if len(sr.frames) != 1 || sr.frames[0].Name != "main.add" {
		t.Fatalf("stackTrace got %+v — the waiter woke with the WRONG response body", sr.frames)
	}
}

// TestInitializedEventBeforeInitializeResponse is RED against copying
// lsp.Start's shape.
//
// The `initialized` event is allowed to arrive BEFORE the response to
// `initialize` — that is the spec, not a race, and it is what debugpy does. A
// client that calls initialize and only THEN starts waiting misses an event
// that already went past; configurationDone never fires and the session hangs
// with no error anywhere. LSP has no equivalent hazard, which is precisely why
// the resemblance between the two clients is dangerous.
//
// The assertion is not "WaitEvent returned" but "configurationDone actually
// reached the adapter", because that is the thing whose absence hangs a real
// session.
func TestInitializedEventBeforeInitializeResponse(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	configurationDone := make(chan struct{})
	seqErr := make(chan error, 1)

	// The client half: the exact sequence internal/app performs.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		if _, _, err := c.InitializeForEval(ctx, "go"); err != nil {
			seqErr <- err
			return
		}
		if _, err := c.Launch(map[string]interface{}{"mode": "debug"}); err != nil {
			seqErr <- err
			return
		}
		if err := c.WaitEvent(ctx, EventInitialized); err != nil {
			seqErr <- err
			return
		}
		if _, err := c.SetBreakpoints(ctx, Source{Path: "/x/main.go"}, []SourceBreakpoint{{Line: 7}}); err != nil {
			seqErr <- err
			return
		}
		if err := c.SetExceptionBreakpoints(ctx, []string{"unrecovered-panic"}); err != nil {
			seqErr <- err
			return
		}
		if err := c.ConfigurationDone(ctx); err != nil {
			seqErr <- err
			return
		}
		seqErr <- nil
	}()

	// The adapter half, ordered to spring the trap.
	go func() {
		initReq := f.readRequest()

		// 🔴 The event goes out FIRST, while the client is still blocked
		// waiting for the initialize response.
		f.event(EventInitialized, nil)
		f.respond(initReq, Capabilities{SupportsConfigurationDoneRequest: true})

		launchReq := f.readRequest()

		for {
			req := f.readRequest()
			switch req.Command {
			case "setBreakpoints":
				f.respond(req, setBreakpointsBody{Breakpoints: []Breakpoint{{ID: 1, Verified: true, Line: 7}}})
			case "setExceptionBreakpoints":
				f.respond(req, struct{}{})
			case "configurationDone":
				f.respond(req, struct{}{})
				// The launch response is deliberately withheld until here —
				// see TestLaunchDoesNotBlockOnItsResponse.
				f.respond(launchReq, struct{}{})
				close(configurationDone)
				return
			default:
				f.t.Errorf("unexpected request %q", req.Command)
				return
			}
		}
	}()

	select {
	case <-configurationDone:
	case <-time.After(testTimeout):
		t.Fatal("configurationDone never reached the adapter — the initialized event that arrived " +
			"before the initialize response was missed, and a real session would hang here with no error")
	}
	if err := <-seqErr; err != nil {
		t.Fatalf("configuration sequence: %v", err)
	}
}

// TestLaunchDoesNotBlockOnItsResponse is RED against a Launch that waits.
//
// The protocol lets an adapter withhold the launch response until
// configurationDone arrives, so blocking on it before sending breakpoints
// deadlocks by design. The fake here withholds it exactly that way; a blocking
// Launch never reaches setBreakpoints and the test times out.
func TestLaunchDoesNotBlockOnItsResponse(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	reachedBreakpoints := make(chan struct{})

	go func() {
		initReq := f.readRequest()
		f.respond(initReq, Capabilities{SupportsConfigurationDoneRequest: true})
		launchReq := f.readRequest()
		f.event(EventInitialized, nil)

		bpReq := f.readRequest()
		close(reachedBreakpoints)
		f.respond(bpReq, setBreakpointsBody{Breakpoints: []Breakpoint{{ID: 1, Verified: true, Line: 7}}})
		f.respond(launchReq, struct{}{}) // only now
	}()

	if _, _, err := c.InitializeForEval(ctx, "go"); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	launchResp, err := c.Launch(map[string]interface{}{"mode": "debug"})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if err := c.WaitEvent(ctx, EventInitialized); err != nil {
		t.Fatalf("wait initialized: %v", err)
	}
	if _, err := c.SetBreakpoints(ctx, Source{Path: "/x/main.go"}, []SourceBreakpoint{{Line: 7}}); err != nil {
		t.Fatalf("setBreakpoints: %v", err)
	}

	select {
	case <-reachedBreakpoints:
	case <-time.After(testTimeout):
		t.Fatal("setBreakpoints was never sent — Launch blocked on a response the adapter withholds until configurationDone")
	}
	select {
	case resp := <-launchResp:
		if !resp.Success {
			t.Errorf("launch response reported failure: %+v", resp)
		}
	case <-time.After(testTimeout):
		t.Fatal("the launch response never arrived on its channel")
	}
}

// TestSetBreakpointsSendsTheWholeFile pins that a call carries every breakpoint
// for the source. setBreakpoints REPLACES the file's set, so a caller that sent
// only the newly added one would silently clear the rest — and the symptom is
// breakpoints that "randomly stop working".
func TestSetBreakpointsSendsTheWholeFile(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	got := make(chan setBreakpointsArgs, 1)
	go func() {
		req := f.readRequest()
		raw, _ := json.Marshal(req.Arguments)
		var args setBreakpointsArgs
		_ = json.Unmarshal(raw, &args)
		got <- args
		f.respond(req, setBreakpointsBody{Breakpoints: []Breakpoint{
			{ID: 1, Verified: true, Line: 7},
			{ID: 2, Verified: true, Line: 12},
			{ID: 3, Verified: true, Line: 20},
		}})
	}()

	want := []SourceBreakpoint{{Line: 7}, {Line: 12}, {Line: 20}}
	bps, err := c.SetBreakpoints(ctx, Source{Path: "/x/main.go"}, want)
	if err != nil {
		t.Fatalf("setBreakpoints: %v", err)
	}
	args := <-got
	if len(args.Breakpoints) != 3 {
		t.Fatalf("adapter received %d breakpoints, want all 3 — the request is whole-file", len(args.Breakpoints))
	}
	if args.Source.Path != "/x/main.go" {
		t.Errorf("source path = %q", args.Source.Path)
	}
	if len(bps) != 3 {
		t.Fatalf("got %d answers, want 3 (positional with the request)", len(bps))
	}
}

// TestSetBreakpointsNilMarshalsAsEmptyArray checks that clearing a file's
// breakpoints sends [] rather than null. A nil Go slice encodes as null, which
// adapters expecting an array reject — so "remove the last breakpoint" would
// error instead of clearing.
func TestSetBreakpointsNilMarshalsAsEmptyArray(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	raw := make(chan []byte, 1)
	go func() {
		req := f.readRequest()
		b, _ := json.Marshal(req.Arguments)
		raw <- b
		f.respond(req, setBreakpointsBody{})
	}()

	if _, err := c.SetBreakpoints(ctx, Source{Path: "/x/main.go"}, nil); err != nil {
		t.Fatalf("setBreakpoints: %v", err)
	}
	body := string(<-raw)
	if !contains(body, `"breakpoints":[]`) {
		t.Fatalf("nil breakpoints did not marshal as an empty array: %s", body)
	}
}

// TestVerifiedBreakpointLineMayDiffer pins that the client returns the line the
// adapter BOUND, not the one we asked for. Reporting the requested line would
// paint the stopped marker somewhere the program never stops.
func TestVerifiedBreakpointLineMayDiffer(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	go func() {
		req := f.readRequest()
		// Asked for line 5 (a comment); the adapter snapped it to 7.
		f.respond(req, setBreakpointsBody{Breakpoints: []Breakpoint{{ID: 1, Verified: true, Line: 7}}})
	}()

	bps, err := c.SetBreakpoints(ctx, Source{Path: "/x/main.go"}, []SourceBreakpoint{{Line: 5}})
	if err != nil {
		t.Fatalf("setBreakpoints: %v", err)
	}
	if len(bps) != 1 {
		t.Fatalf("got %d breakpoints, want 1", len(bps))
	}
	if bps[0].Line != 7 {
		t.Errorf("bound line = %d, want the adapter's 7 rather than the requested 5", bps[0].Line)
	}
	if !bps[0].HasLine() {
		t.Error("HasLine() false for a verified breakpoint with a line")
	}
}

// TestFailedResponseIsAnErrorNotAnEmptyResult is the client-level half of the
// success:false trap: a refusal must come back as an error carrying the
// adapter's reason, never as a successful empty stack trace.
func TestFailedResponseIsAnErrorNotAnEmptyResult(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	go func() {
		req := f.readRequest()
		f.seq++
		f.write(Response{
			Seq: f.seq, Type: TypeResponse, RequestSeq: req.Seq, Success: false,
			Command: req.Command, Message: "Unable to produce stack trace",
			Body: json.RawMessage(`{"error":{"id":2004,"format":"unknown goroutine 999999"}}`),
		})
	}()

	frames, err := c.StackTrace(ctx, 999999, 0)
	if err == nil {
		t.Fatalf("a refused stackTrace returned no error and %d frames — an error is "+
			"indistinguishable from a program with no stack", len(frames))
	}
	if !contains(err.Error(), "unknown goroutine 999999") {
		t.Errorf("error %q does not carry the adapter's reason from body.error.format", err)
	}
}

// TestAdapterDeathPostsSyntheticTerminated covers the mid-session crash: on
// read-loop EOF the client must synthesise a terminated event and unblock every
// waiter. Without it the UI sits in "stopped" forever with F5 bound to a dead
// client, and nothing on screen says why.
func TestAdapterDeathPostsSyntheticTerminated(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	callDone := make(chan error, 1)
	go func() {
		_, err := c.Threads(ctx)
		callDone <- err
	}()
	f.readRequest() // let the request land, then die without answering

	waitDone := make(chan error, 1)
	go func() { waitDone <- c.WaitEvent(ctx, EventStopped) }()
	time.Sleep(20 * time.Millisecond) // let the waiter register

	f.conn.Close()

	if !col.waitForEventName(t, EventTerminated) {
		t.Fatalf("no synthetic terminated event after the adapter died; saw %v", col.names())
	}
	select {
	case err := <-callDone:
		if err == nil {
			t.Error("an in-flight request returned success after the adapter died")
		}
	case <-time.After(testTimeout):
		t.Fatal("an in-flight request hung forever after the adapter died")
	}
	select {
	case <-waitDone:
	case <-time.After(testTimeout):
		t.Fatal("a WaitEvent caller hung forever after the adapter died")
	}
}

// TestEventsAreDeliveredInOrder checks that every event type stage 2 cares
// about reaches OnEvent. An event nobody handles is how a session hangs with
// nothing to explain it, so the list here is the full stage-2 set.
func TestEventsAreDeliveredInOrder(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	want := []string{
		EventInitialized, EventProcess, EventOutput, EventThread,
		EventBreakpoint, EventStopped, EventContinued, EventExited, EventTerminated,
	}
	go func() {
		for _, name := range want {
			f.event(name, nil)
		}
	}()

	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) && len(col.names()) < len(want) {
		time.Sleep(5 * time.Millisecond)
	}
	got := col.names()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %q, want %q (order must be preserved)", i, got[i], want[i])
		}
	}
}

// TestCapabilitiesEventUpdatesCaps checks the late-capabilities path: an
// adapter may revise what it told us at initialize, and Caps() has to stay
// authoritative or Disconnect picks the wrong shutdown.
func TestCapabilitiesEventUpdatesCaps(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	if c.Caps().SupportsTerminateRequest {
		t.Fatal("fresh client already claims terminate support")
	}
	go f.event(EventCapabilities, CapabilitiesEvent{
		Capabilities: Capabilities{SupportsTerminateRequest: true},
	})

	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		if c.Caps().SupportsTerminateRequest {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a capabilities event did not update Caps()")
}

// TestWaitEventReturnsForAnAlreadySeenEvent isolates the buffering rule from
// the full handshake: an event that arrived before anyone asked must still
// satisfy a later wait.
func TestWaitEventReturnsForAnAlreadySeenEvent(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	go f.event(EventInitialized, nil)
	if !col.waitForEventName(t, EventInitialized) {
		t.Fatal("the event never arrived at all")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.WaitEvent(ctx, EventInitialized); err != nil {
		t.Fatalf("WaitEvent for an already-seen event: %v — a real session hangs here", err)
	}
}

// TestWaitEventTimesOutForAnEventThatNeverComes checks the other direction: the
// buffering must not make every wait succeed.
func TestWaitEventTimesOutForAnEventThatNeverComes(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.WaitEvent(ctx, EventStopped); err == nil {
		t.Fatal("WaitEvent returned success for an event that was never sent")
	}
}

// TestShortSocketPathFitsTheAFUnixLimit guards the trap that surfaces as "the
// adapter never started" rather than as a path error. A path derived from
// t.TempDir() is ~97 characters before a filename is even appended, which is
// why StartCommand builds its own.
func TestShortSocketPathFitsTheAFUnixLimit(t *testing.T) {
	sock, err := shortSocketPath()
	if err != nil {
		t.Fatalf("shortSocketPath: %v", err)
	}
	defer os.RemoveAll(filepath.Dir(sock))

	if len(sock) > 100 {
		t.Fatalf("socket path %q is %d bytes — over the ~104 byte AF_UNIX cap", sock, len(sock))
	}
	// Prove it actually binds, which is the property that matters. A length
	// assertion alone would pass on a platform with a different limit.
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("could not bind %q (%d bytes): %v", sock, len(sock), err)
	}
	ln.Close()

	// And demonstrate the trap is real: a t.TempDir()-derived path is longer.
	tooLong := t.TempDir() + "/dap.sock"
	t.Logf("t.TempDir() socket path would be %d bytes: %s", len(tooLong), tooLong)
}

// TestSteppingRequestsAreSpelledCorrectly pins the three step commands' wire
// spelling and their argument.
//
// 🔴 The names are camelCase and the protocol has no tolerance for a miss:
// "stepin" or "step_in" comes back as an unknown-command error, and the app
// surfaces that on a status line the user has probably stopped reading. Worse,
// each of them takes a threadId and NOT a frameId, and an adapter handed a
// frame id where a thread id belongs steps some other goroutine.
func TestSteppingRequestsAreSpelledCorrectly(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)

	for _, tc := range []struct {
		command string
		call    func(context.Context) error
	}{
		{"next", func(ctx context.Context) error { return c.Next(ctx, 17) }},
		{"stepIn", func(ctx context.Context) error { return c.StepIn(ctx, 17) }},
		{"stepOut", func(ctx context.Context) error { return c.StepOut(ctx, 17) }},
		{"pause", func(ctx context.Context) error { return c.Pause(ctx, 17) }},
	} {
		done := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		go func() { done <- tc.call(ctx) }()

		req := f.readRequest()
		if req.Command != tc.command {
			t.Errorf("request command = %q, want %q", req.Command, tc.command)
		}
		args, _ := json.Marshal(req.Arguments)
		var got threadArgs
		if err := json.Unmarshal(args, &got); err != nil {
			t.Fatalf("%s arguments: %v (raw %s)", tc.command, err, args)
		}
		if got.ThreadID != 17 {
			t.Errorf("%s carried threadId %d, want 17 (raw %s)", tc.command, got.ThreadID, args)
		}
		f.respond(req, struct{}{})
		if err := <-done; err != nil {
			t.Errorf("%s: %v", tc.command, err)
		}
		cancel()
	}
}

// TestScopesAndVariablesCarryTheRightHandles pins that scopes takes a frameId
// and variables takes a variablesReference — two integers that are freely
// interchangeable as far as the wire is concerned, and whose confusion produces
// a plausible wrong answer rather than an error.
func TestScopesAndVariablesCarryTheRightHandles(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	type result struct {
		scopes []Scope
		vars   []Variable
		err    error
	}
	done := make(chan result, 1)
	go func() {
		sc, err := c.Scopes(ctx, 1004)
		if err != nil {
			done <- result{err: err}
			return
		}
		v, err := c.Variables(ctx, sc[0].VariablesReference, 0, 200)
		done <- result{scopes: sc, vars: v, err: err}
	}()

	req := f.readRequest()
	if req.Command != "scopes" {
		t.Fatalf("first request = %q, want scopes", req.Command)
	}
	raw, _ := json.Marshal(req.Arguments)
	if !contains(string(raw), `"frameId":1004`) {
		t.Errorf("scopes arguments = %s, want frameId 1004", raw)
	}
	f.respond(req, scopesBody{Scopes: []Scope{{Name: "Locals", VariablesReference: 1000}}})

	req = f.readRequest()
	if req.Command != "variables" {
		t.Fatalf("second request = %q, want variables", req.Command)
	}
	raw, _ = json.Marshal(req.Arguments)
	if !contains(string(raw), `"variablesReference":1000`) {
		t.Errorf("variables arguments = %s, want the SCOPE's reference 1000, not the frame id", raw)
	}
	f.respond(req, variablesBody{Variables: []Variable{{Name: "sum", Value: "5", Type: "int"}}})

	res := <-done
	if res.err != nil {
		t.Fatalf("chain: %v", res.err)
	}
	if len(res.vars) != 1 || res.vars[0].Name != "sum" || res.vars[0].Value != "5" {
		t.Errorf("variables = %+v", res.vars)
	}
}

// TestVariablePagingIsOnlySentWhenTheAdapterSupportsIt is the gate's oracle,
// driven from BOTH sides.
//
// 🔴 Sending start/count to an adapter without supportsVariablePaging is not a
// harmless extra: it IGNORES them rather than refusing, so the client would
// believe it had bounded an answer it had not — and delve is exactly that
// adapter (measured: it omits the capability). A test that only checked the
// supported case would leave the dangerous half unmeasured.
func TestVariablePagingIsOnlySentWhenTheAdapterSupportsIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		paging  bool
		wantKey bool
	}{
		{"adapter without paging (delve)", false, false},
		{"adapter with paging", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newFakePair(t, Handlers{})
			defer stopFake(c, f)

			c.mu.Lock()
			c.caps = Capabilities{SupportsVariablePaging: tc.paging}
			c.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := c.Variables(ctx, 1000, 0, 200)
				done <- err
			}()

			req := f.readRequest()
			raw, _ := json.Marshal(req.Arguments)
			if got := contains(string(raw), `"count":200`); got != tc.wantKey {
				t.Errorf("arguments %s carried count=%v, want %v", raw, got, tc.wantKey)
			}
			f.respond(req, variablesBody{})
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestStopFallsBackToDisconnectWithoutTerminateSupport is the guard for the
// measured delve behaviour: supportsTerminateRequest is ABSENT from its
// capabilities, so a stop wired straight to `terminate` would come back as an
// unknown command — the editor would drop the session, the debugged process
// would keep running, and nothing on screen would say so.
func TestStopFallsBackToDisconnectWithoutTerminateSupport(t *testing.T) {
	c, f := newFakePair(t, Handlers{})

	// No capabilities at all: exactly what delve reports for this one.
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.TerminateOrDisconnect(ctx) }()

	req := f.readRequest()
	if req.Command != "disconnect" {
		t.Fatalf("request = %q, want disconnect — terminate is not supported here", req.Command)
	}
	raw, _ := json.Marshal(req.Arguments)
	if !contains(string(raw), `"terminateDebuggee":true`) {
		t.Errorf("disconnect arguments = %s, want terminateDebuggee true or the debuggee outlives us", raw)
	}
	f.respond(req, struct{}{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	stopFake(c, f)
}

// TestTerminateIsUsedWhenAdvertised covers the other branch, and it is why
// isShutdownCommand exempts terminate as well as disconnect.
//
// 🔴 Stop marks the client closed BEFORE asking it to end the debuggee. With
// only disconnect exempt from that guard, terminate would be refused by our own
// code, silently fall through to disconnect, and appear to work — leaving the
// polite path permanently unreachable while still looking tested.
func TestTerminateIsUsedWhenAdvertised(t *testing.T) {
	c, f := newFakePair(t, Handlers{})

	c.mu.Lock()
	c.caps = Capabilities{SupportsTerminateRequest: true}
	c.closed = true // as Stop leaves it
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.TerminateOrDisconnect(ctx) }()

	req := f.readRequest()
	if req.Command != "terminate" {
		t.Fatalf("request = %q, want terminate for an adapter that advertises it", req.Command)
	}
	f.respond(req, struct{}{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	stopFake(c, f)
}

// TestTerminateRefusalStillKillsTheDebuggee pins the fall-through: an adapter
// may advertise terminate and still refuse a particular one, and "we asked
// nicely and it said no" must not be the end of the story when a live process
// is at stake.
func TestTerminateRefusalStillKillsTheDebuggee(t *testing.T) {
	c, f := newFakePair(t, Handlers{})

	c.mu.Lock()
	c.caps = Capabilities{SupportsTerminateRequest: true}
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.TerminateOrDisconnect(ctx) }()

	req := f.readRequest()
	if req.Command != "terminate" {
		t.Fatalf("first request = %q, want terminate", req.Command)
	}
	f.seq++
	f.write(Response{
		Seq: f.seq, Type: TypeResponse, RequestSeq: req.Seq,
		Success: false, Command: "terminate", Message: "not right now",
	})

	req = f.readRequest()
	if req.Command != "disconnect" {
		t.Fatalf("after a refused terminate the request was %q, want disconnect", req.Command)
	}
	f.respond(req, struct{}{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	stopFake(c, f)
}

// TestInitializeClaimsOnlyWhatWeHonour pins the capability declaration: exactly
// what this client does, and nothing it does not.
//
// 🔴 The two reverse-request capabilities go OPPOSITE ways, and each direction
// is the correct one for a different reason. runInTerminal stays false because
// this editor owns the only terminal there is and genuinely cannot run a
// debuggee in another — claiming it would make an adapter send a request it then
// blocks on, for something we would have to refuse anyway. startDebugging is
// true because the handler is real: js-debug's session only exists once it has
// been honoured. Leaving THAT one false while implementing it is the mirror
// mistake, and the quieter of the two.
func TestInitializeClaimsOnlyWhatWeHonour(t *testing.T) {
	args := initializeArgsForClient("go")
	if !args.SupportsVariableType {
		t.Error("supportsVariableType is not claimed, but the variables picker reads Variable.Type")
	}
	if !args.SupportsVariablePaging {
		t.Error("supportsVariablePaging is not claimed, but Variables sends start/count")
	}
	if args.SupportsRunInTerminalRequest {
		t.Error("supportsRunInTerminalRequest is claimed; nothing here runs a debuggee in a terminal")
	}
	if !args.SupportsStartDebuggingRequest {
		t.Error("supportsStartDebuggingRequest is not claimed, but readLoop answers one and " +
			"AwaitChildSession is what makes js-debug's session exist at all")
	}
	if !args.LinesStartAt1 || !args.ColumnsStartAt1 {
		t.Error("the 1-based declaration this package's whole coordinate contract rests on is missing")
	}
}

// contains is a tiny substring helper so assertions read as prose.
func contains(hay, needle string) bool {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if hay[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// TestEvaluateCarriesTheFrameAndContext pins the pair that decides WHICH scope
// an expression is evaluated in.
//
// 🔴 frameId and context are not independent knobs. "watch" plus a frame id
// evaluates in that frame; "repl" with no frame evaluates globally. Both delve
// and debugpy accept the wrong combination and answer it — from another scope,
// with no error — so a mistake here renders as a plausible number rather than as
// a failure. The absence of frameId when there is no frame is asserted on the
// RAW JSON, because `"frameId": 0` is a question about frame zero rather than
// the absence of a question.
func TestEvaluateCarriesTheFrameAndContext(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	type outcome struct {
		res EvaluateResult
		err error
	}

	// --- stopped: watch, in a frame -----------------------------------------
	done := make(chan outcome, 1)
	go func() {
		res, err := c.Evaluate(ctx, "sum", 1000, EvalContextWatch)
		done <- outcome{res, err}
	}()

	req := f.readRequest()
	if req.Command != "evaluate" {
		t.Fatalf("command = %q, want evaluate", req.Command)
	}
	raw, err := json.Marshal(req.Arguments)
	if err != nil {
		t.Fatal(err)
	}
	var args map[string]interface{}
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatal(err)
	}
	if args["expression"] != "sum" {
		t.Errorf("expression = %v, want sum", args["expression"])
	}
	if args["context"] != EvalContextWatch {
		t.Errorf("context = %v, want %q", args["context"], EvalContextWatch)
	}
	if got, ok := args["frameId"].(float64); !ok || int(got) != 1000 {
		t.Errorf("frameId = %v, want 1000 — without it the expression is evaluated in the wrong scope", args["frameId"])
	}
	f.respond(req, EvaluateResult{Result: "5", Type: "int"})

	got := <-done
	if got.err != nil {
		t.Fatalf("Evaluate: %v", got.err)
	}
	if got.res.Result != "5" || got.res.Type != "int" {
		t.Errorf("result = %+v, want 5/int", got.res)
	}

	// --- running: repl, no frame -------------------------------------------
	go func() {
		res, err := c.Evaluate(ctx, "os.Args", 0, EvalContextRepl)
		done <- outcome{res, err}
	}()
	req = f.readRequest()
	raw, _ = json.Marshal(req.Arguments)
	args = map[string]interface{}{}
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatal(err)
	}
	if _, present := args["frameId"]; present {
		t.Errorf("frameId is present (%v) with no frame to evaluate in; "+
			"that asks about frame zero rather than asking without a frame", args["frameId"])
	}
	if args["context"] != EvalContextRepl {
		t.Errorf("context = %v, want %q", args["context"], EvalContextRepl)
	}
	f.respond(req, EvaluateResult{Result: "[]"})
	if got := <-done; got.err != nil {
		t.Fatalf("Evaluate (repl): %v", got.err)
	}
}

// TestEvaluateSurfacesARefusal checks a refused evaluate comes back as an error
// rather than as an empty result.
//
// 🔴 A failed response still carries a body, and unmarshalling it into
// EvaluateResult yields the zero value — i.e. "" — which reads as "this
// expression evaluated to nothing" instead of "that symbol is not in scope
// here". call() checks Success before touching Body precisely so this cannot
// happen, and this is the evaluate-shaped guard for it.
func TestEvaluateSurfacesARefusal(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	errc := make(chan error, 1)
	go func() {
		_, err := c.Evaluate(ctx, "nope", 1, EvalContextWatch)
		errc <- err
	}()

	req := f.readRequest()
	f.seq++
	body, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{"id": 2010, "format": "could not find symbol value for nope"},
	})
	f.write(Response{
		Seq: f.seq, Type: TypeResponse, RequestSeq: req.Seq,
		Success: false, Command: "evaluate", Body: body,
	})

	err := <-errc
	if err == nil {
		t.Fatal("a refused evaluate returned no error; the caller would show an empty value")
	}
	if !strings.Contains(err.Error(), "could not find symbol value") {
		t.Errorf("error = %v, want the adapter's own explanation", err)
	}
}

// stdioScriptClient spawns a /bin/sh adapter over the STDIO transport, which is
// the branch delve can never exercise.
func stdioScriptClient(t *testing.T, script string, h Handlers) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the /bin/sh adapter stub is POSIX-only")
	}
	c, err := StartCommand(context.Background(), "sh-adapter", Command{
		Argv:      []string{"/bin/sh", "-c", script},
		Transport: TransportStdio,
	}, t.TempDir(), h)
	if err != nil {
		t.Fatalf("StartCommand(stdio): %v", err)
	}
	t.Cleanup(c.Stop)
	return c
}

// TestStdioTransportReadsFramedEvents proves the second transport actually
// reads: a process that writes one Content-Length framed event to its stdout is
// demultiplexed by the same read loop the socket transport uses.
//
// Without this the stdio branch would be covered only by the live debugpy
// oracle, which skips on a machine with no debugpy — so the transport that the
// whole "DefaultAdapters is an abstraction" claim rests on would have no
// unconditional test at all.
func TestStdioTransportReadsFramedEvents(t *testing.T) {
	body := `{"seq":1,"type":"event","event":"initialized"}`
	script := fmt.Sprintf("printf 'Content-Length: %d\\r\\n\\r\\n%%s' '%s'; sleep 2", len(body), body)

	var col collector
	c := stdioScriptClient(t, script, col.handlers())

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := c.WaitEvent(ctx, EventInitialized); err != nil {
		t.Fatalf("no initialized event over stdio: %v (events %v)", err, col.names())
	}
}

// TestStdioTransportWritesFramedRequests proves the other direction: a request
// reaches the adapter's STDIN, framed exactly as the socket transport frames it.
//
// The adapter here is `cat`, which copies its stdin to a file and exits at EOF —
// so this also covers the shutdown contract, since the file is only complete
// because Stop closed the pipe.
func TestStdioTransportWritesFramedRequests(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the /bin/sh adapter stub is POSIX-only")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "stdin.txt")

	var col collector
	c, err := StartCommand(context.Background(), "cat-adapter", Command{
		Argv:      []string{"/bin/sh", "-c", "cat > " + out},
		Transport: TransportStdio,
	}, dir, col.handlers())
	if err != nil {
		t.Fatalf("StartCommand(stdio): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_, _ = c.Threads(ctx) // never answered; the point is what went out
	c.Stop()              // closes stdin, so cat sees EOF and flushes

	deadline := time.Now().Add(testTimeout)
	var data []byte
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(out); err == nil && len(b) > 0 {
			data = b
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := string(data)
	if !strings.Contains(got, "Content-Length: ") {
		t.Fatalf("the adapter's stdin got %q, with no Content-Length frame", got)
	}
	if !strings.Contains(got, `"command":"threads"`) {
		t.Errorf("the adapter's stdin got %q, which does not carry the request", got)
	}
}

// TestStdioAdapterDeathIsReported pins how the stdio transport surfaces an
// adapter that dies on startup.
//
// 🔴 There is no accept to fail on this transport, so StartCommand CANNOT report
// it — the failure arrives one step later, as EOF on the read loop. What must
// still happen is the two things the UI depends on: a synthetic `terminated`
// event so the session does not sit in "running" forever, and the adapter's own
// stderr on the log so "connection lost" is not the whole story. `No module
// named debugpy` is the real-world spelling of this.
func TestStdioAdapterDeathIsReported(t *testing.T) {
	var col collector
	c := stdioScriptClient(t, "echo 'No module named debugpy' >&2; exit 1", col.handlers())

	if !col.waitForEventName(t, EventTerminated) {
		t.Fatalf("a dead stdio adapter produced no terminated event; events %v", col.names())
	}
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		col.mu.Lock()
		joined := strings.Join(col.logs, " | ")
		col.mu.Unlock()
		if strings.Contains(joined, "No module named debugpy") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	col.mu.Lock()
	logs := append([]string(nil), col.logs...)
	col.mu.Unlock()
	t.Fatalf("the adapter's stderr never reached the log; logs %v", logs)

	_ = c
}

// -----------------------------------------------------------------------------
// Reverse requests and child sessions (js-debug)
// -----------------------------------------------------------------------------

// reverseRequest sends a request FROM the fake adapter TO the client and returns
// the seq it used, so a test can prove the answer is addressed to this request
// and not to some other traffic in flight.
func (f *fakeAdapter) reverseRequest(command string, args interface{}) int {
	f.t.Helper()
	f.seq++
	seq := f.seq
	f.write(Request{Seq: seq, Type: TypeRequest, Command: command, Arguments: args})
	return seq
}

// readResponse reads one framed RESPONSE from the client.
//
// A sibling of readRequest rather than a reuse of it: Request has no Success
// field, so decoding an answer as one would silently discard the very thing a
// refusal test is about.
func (f *fakeAdapter) readResponse() Response {
	f.t.Helper()
	body, err := readMessage(f.r)
	if err != nil {
		f.t.Fatalf("fake adapter read: %v", err)
	}
	var resp Response
	if err := json.Unmarshal(body, &resp); err != nil {
		f.t.Fatalf("fake adapter decode: %v", err)
	}
	return resp
}

// TestSecondStartDebuggingIsRefusedLoudly pins the scope decision: this client
// tracks ONE active leaf session, and an adapter asking for a second is told no
// in a way the user can see.
//
// 🔴 Both quiet alternatives are worse than the refusal. Dropping the request
// leaves the adapter BLOCKED on it forever — a reverse request is a request, and
// js-debug waits for its answer — so the session stops making progress with
// nothing logged. Accepting it would REPLACE the session on screen: the user
// would step through a browser while the server they set a breakpoint in ran to
// completion unobserved, which is the failure that renders as a plausible,
// wrong debugger.
//
// The first request must still be honoured, which is why this drives both: a
// guard that refused everything would pass a test that only sent one.
func TestSecondStartDebuggingIsRefusedLoudly(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	firstSeq := f.reverseRequest(CommandStartDebugging, map[string]interface{}{
		"request": "launch",
		"configuration": map[string]interface{}{
			"type": "pwa-node", "name": "server.js [4242]", "__pendingTargetId": "aaa",
		},
	})
	first := f.readResponse()
	if !first.Success {
		t.Fatalf("the FIRST startDebugging was refused (%+v); the leaf session would never exist", first)
	}
	if first.RequestSeq != firstSeq {
		t.Errorf("answered request_seq %d, want %d — the adapter is waiting on a different request",
			first.RequestSeq, firstSeq)
	}
	if first.Command != CommandStartDebugging {
		t.Errorf("answer names command %q, want %q", first.Command, CommandStartDebugging)
	}

	cs, err := c.AwaitChildSession(ctx)
	if err != nil {
		t.Fatalf("the accepted child session was never delivered: %v", err)
	}
	if cs.Request != "launch" || cs.Configuration["__pendingTargetId"] != "aaa" {
		t.Fatalf("the delivered child session is not the one asked for: %+v", cs)
	}

	// --- the second one -----------------------------------------------------
	const declined = "localhost:3000"
	secondSeq := f.reverseRequest(CommandStartDebugging, map[string]interface{}{
		"request": "launch",
		"configuration": map[string]interface{}{
			"type": "pwa-chrome", "name": declined, "__pendingTargetId": "bbb",
		},
	})
	second := f.readResponse()
	if second.RequestSeq != secondSeq {
		t.Fatalf("answered request_seq %d, want %d", second.RequestSeq, secondSeq)
	}
	if second.Success {
		t.Fatal("the SECOND startDebugging was ACCEPTED. Only one leaf session is tracked, so " +
			"this either replaces the session the user is looking at or is dropped on the floor; " +
			"both leave a live process nobody is debugging.")
	}
	if second.Message == "" {
		t.Error("the refusal carries no message, so the adapter is told no for no stated reason")
	}

	// Refused is not the same as swallowed: the user has to be able to see WHICH
	// session was declined, or a browser silently failing to attach looks like a
	// broken debugger rather than a deliberate limit.
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		col.mu.Lock()
		joined := strings.Join(col.logs, " | ")
		col.mu.Unlock()
		if strings.Contains(joined, declined) {
			t.Logf("the declined session was surfaced: %s", joined)
			// And nothing was queued behind it: a refused request must not be
			// delivered as if it had been accepted.
			short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancelShort()
			if extra, err := c.AwaitChildSession(short); err == nil {
				t.Fatalf("a refused child session was delivered anyway: %+v", extra)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	col.mu.Lock()
	logs := append([]string(nil), col.logs...)
	col.mu.Unlock()
	t.Fatalf("the second startDebugging was refused SILENTLY — no log names %q. logs: %v",
		declined, logs)
}

// TestUnknownReverseRequestIsAnsweredNotIgnored is the other half of the reverse
// request contract.
//
// 🔴 readLoop used to `continue` past every reverse request with a comment
// saying nothing answers one. That is not a decline, it is a HANG: the adapter
// is blocked until it gets a response, so a request we never intend to honour
// still has to be answered. runInTerminal is the realistic one — this editor
// owns the only terminal there is and genuinely cannot run a debuggee in
// another, so refusing it is correct and staying silent is not.
func TestUnknownReverseRequestIsAnsweredNotIgnored(t *testing.T) {
	var col collector
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	seq := f.reverseRequest("runInTerminal", map[string]interface{}{
		"kind": "integrated", "args": []string{"node", "app.js"},
	})
	resp := f.readResponse()
	if resp.RequestSeq != seq {
		t.Fatalf("answered request_seq %d, want %d", resp.RequestSeq, seq)
	}
	if resp.Success {
		t.Error("runInTerminal was ACCEPTED; nothing here runs a debuggee in a terminal")
	}
	if resp.Message == "" {
		t.Error("the refusal carries no message")
	}
	if resp.Command != "runInTerminal" {
		t.Errorf("answer names command %q, want runInTerminal", resp.Command)
	}
}

// jsDebugCapabilitiesBody is js-debug 1.117.0's initialize body, copied from the
// wire. Trimmed to the keys this client reads, plus the two that make the
// terminate decision a real choice rather than a default.
//
// 🔴 supportsTerminateRequest is present and FALSE here, where delve OMITS it —
// and `supportTerminateDebuggee` (no "s", a different key meaning something
// else) is true right beside it. That pair is the whole reason this fixture is
// spelled out rather than reusing the delve-shaped "no capabilities at all"
// case: a client that read the wrong key, or that treated present-and-false
// differently from absent, would pass the existing test and send a `terminate`
// this adapter does not implement.
const jsDebugCapabilitiesBody = `{
  "supportsConfigurationDoneRequest": true,
  "supportsConditionalBreakpoints": true,
  "supportsHitConditionalBreakpoints": true,
  "supportsLogPoints": true,
  "supportsFunctionBreakpoints": false,
  "supportsEvaluateForHovers": true,
  "supportsTerminateRequest": false,
  "supportTerminateDebuggee": true,
  "exceptionBreakpointFilters": [
    {"filter": "all", "label": "Caught Exceptions", "default": false},
    {"filter": "uncaught", "label": "Uncaught Exceptions", "default": false}
  ]
}`

// TestJsDebugFallsBackToDisconnectWhenTerminateUnsupported drives js-debug's real
// capability answer through Initialize and proves the shutdown route it forces.
//
// 🔴 The capabilities come through the REAL Initialize rather than being poked
// into c.caps, because the claim is about what this client concludes from what
// js-debug actually says — including that `supportTerminateDebuggee: true`
// sitting next to it does NOT make `terminate` available. Sending terminate to
// an adapter that never claimed it comes back as an unknown command, the editor
// drops the session, and the node process keeps running with nothing on screen
// to say so.
func TestJsDebugFallsBackToDisconnectWhenTerminateUnsupported(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	caps := make(chan Capabilities, 1)
	go func() {
		got, _, err := c.InitializeForEval(ctx, "pwa-node")
		if err != nil {
			t.Errorf("initialize: %v", err)
		}
		caps <- got
	}()

	req := f.readRequest()
	if req.Command != "initialize" {
		t.Fatalf("first request = %q, want initialize", req.Command)
	}
	f.seq++
	f.write(Response{
		Seq: f.seq, Type: TypeResponse, RequestSeq: req.Seq, Success: true,
		Command: "initialize", Body: json.RawMessage(jsDebugCapabilitiesBody),
	})

	got := <-caps
	if got.SupportsTerminateRequest {
		t.Fatal("read supportsTerminateRequest as true from js-debug's answer, where it is false")
	}
	if !got.SupportsConditionalBreakpoints || !got.SupportsLogPoints {
		t.Errorf("js-debug's conditional/logpoint support was lost in decoding: %+v", got)
	}

	done := make(chan error, 1)
	go func() { done <- c.TerminateOrDisconnect(ctx) }()

	req = f.readRequest()
	if req.Command == "terminate" {
		t.Fatal("sent `terminate` to js-debug, which reports supportsTerminateRequest:false. " +
			"It answers with an unknown-command error, the editor drops the session, and the " +
			"debugged node process is left running.")
	}
	if req.Command != "disconnect" {
		t.Fatalf("request = %q, want disconnect", req.Command)
	}
	raw, _ := json.Marshal(req.Arguments)
	if !contains(string(raw), `"terminateDebuggee":true`) {
		t.Errorf("disconnect arguments = %s, want terminateDebuggee true or the debuggee outlives us", raw)
	}
	f.respond(req, struct{}{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestEvaluateSendsFrameZero is the guard for the assumption js-debug falsified.
//
// 🔴 evaluateArgs.FrameID was an int with omitempty, justified by a comment
// stating that frame 0 is not a valid frame id. That was true of delve and false
// of js-debug, whose innermost frame is {"id":0}. omitempty dropped the field,
// so an evaluate meant for the frame the user was looking at was answered
// globally — the live oracle read `Uncaught ReferenceError: a is not defined`
// for a variable in scope on the stopped line.
//
// A fixture-only test cannot catch that on its own, which is why this asserts on
// the WIRE: the field has to be present and zero, not absent.
func TestEvaluateSendsFrameZero(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	go func() { _, _ = c.Evaluate(ctx, "a", 0, EvalContextWatch) }()
	req := f.readRequest()
	raw, _ := json.Marshal(req.Arguments)
	if !contains(string(raw), `"frameId":0`) {
		t.Fatalf("evaluate arguments = %s — frame 0 was DROPPED, so the expression is evaluated "+
			"globally instead of in the frame the user is looking at", raw)
	}
	f.respond(req, EvaluateResult{Result: "2"})

	// The other half: with no frame to evaluate in, the field must be ABSENT
	// rather than sent as zero, which would ask about frame zero instead.
	go func() { _, _ = c.Evaluate(ctx, "a", 0, EvalContextRepl) }()
	req = f.readRequest()
	raw, _ = json.Marshal(req.Arguments)
	if contains(string(raw), `"frameId"`) {
		t.Fatalf("evaluate arguments = %s — a repl evaluate with no stop must not name a frame", raw)
	}
	f.respond(req, EvaluateResult{Result: "2"})
}

// TestAChildSessionRefusesAGrandchildLoudly pins the second half of the
// one-leaf rule, which was enforced only on the root.
//
// 🔴 newClient leaves childClaimed false, so a LEAF that received its own
// startDebugging answered success:true, buffered the request into childReq, and
// dropped it — nothing ever calls AwaitChildSession on a leaf. The adapter then
// believes we opened a session we never opened, and the debuggee's worker waits
// for a debugger that never attaches. Nothing anywhere says so.
//
// It is unreachable while only Node is debugged, and becomes reachable the
// moment a browser target ships: any page with a web worker or a service worker
// nests a session under the leaf.
func TestAChildSessionRefusesAGrandchildLoudly(t *testing.T) {
	var col collector
	// newFakePair gives a client built the way DialChild builds a leaf.
	c, f := newFakePair(t, col.handlers())
	defer stopFake(c, f)

	// Claim it exactly as DialChild now does.
	c.mu.Lock()
	c.childClaimed = true
	c.mu.Unlock()

	seq := f.reverseRequest(CommandStartDebugging, map[string]interface{}{
		"request": "launch",
		"configuration": map[string]interface{}{
			"type": "pwa-chrome", "name": "worker.js", "__pendingTargetId": "zzz",
		},
	})
	got := f.readResponse()

	if got.Success {
		t.Fatal("a grandchild session was ACCEPTED — nothing dials it, so the adapter " +
			"waits forever for a debugger that will never attach")
	}
	if got.RequestSeq != seq {
		t.Errorf("answered request_seq %d, want %d", got.RequestSeq, seq)
	}
	if got.Message == "" {
		t.Error("refused with no message; the adapter learns nothing about why")
	}
	// Refused is not the same as swallowed: the user has to be able to see WHICH
	// session was declined, matching the root's refusal.
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		col.mu.Lock()
		joined := strings.Join(col.logs, " | ")
		col.mu.Unlock()
		if strings.Contains(joined, "worker.js") {
			t.Logf("the declined grandchild was surfaced: %s", joined)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	col.mu.Lock()
	logs := append([]string(nil), col.logs...)
	col.mu.Unlock()
	t.Fatalf("the grandchild was refused SILENTLY — no log names it. logs: %v", logs)
}

// A request whose context has already expired is never handed to the adapter: a timed-out
// side-effecting evaluate must not execute later.
func TestCallWithExpiredContextSendsNothing(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Evaluate(ctx, "x = 1", 0, EvalContextRepl); !errors.Is(err, errNotSent) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want errNotSent wrapping context.Canceled", err)
	}
	_ = f.conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := readMessage(f.r); err == nil {
		t.Fatal("the adapter received a request from a cancelled context")
	}
}

// The write is bounded by the request's own deadline, not only writeTimeout: with an adapter that
// never reads, the call gives up at the context deadline and the request is never delivered.
func TestCallWriteDeadlineFollowsContextDeadline(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Evaluate(ctx, "x = 1", 0, EvalContextRepl); err == nil {
		t.Fatal("Evaluate succeeded against an adapter that never reads")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("the write outlived its 150 ms context: took %v (writeTimeout is %v)", elapsed, writeTimeout)
	}
	_ = f.conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := readMessage(f.r); err == nil {
		t.Fatal("the request was delivered after its context deadline")
	}
}

// An EARLY cancel (before any deadline) aborts a blocked write: the call returns promptly and the
// request is never delivered later.
func TestEarlyCancelAbortsABlockedWrite(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, cancel)
	start := time.Now()
	if _, err := c.callCancellable(ctx, true, "evaluate", map[string]interface{}{"expression": "x = 1"}); !errors.Is(err, errNotSent) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want errNotSent wrapping context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("an early cancel did not abort the blocked write: %v", elapsed)
	}
	time.Sleep(200 * time.Millisecond)
	_ = f.conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := readMessage(f.r); err == nil {
		t.Fatal("a cancelled request reached the adapter")
	}
}

// Waiting behind another write respects the caller's context: with the write slot held by a
// stuck write, a short-deadline call gives up at its deadline and sends nothing.
func TestWriteContentionRespectsTheContext(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)
	long, cancelLong := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelLong()
	go func() {
		_, _ = c.callCancellable(long, true, "evaluate", map[string]interface{}{"expression": "first"})
	}()
	time.Sleep(50 * time.Millisecond)
	short, cancelShort := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelShort()
	start := time.Now()
	_, err := c.Evaluate(short, "second", 0, EvalContextRepl)
	if err == nil || !errors.Is(err, errNotSent) {
		t.Fatalf("contended call: err = %v, want errNotSent", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waiting for the write slot outlived the 150 ms context: %v", elapsed)
	}
}

// A write that moved some but not all bytes leaves the stream corrupt: the connection is closed.
func TestPartialWriteClosesTheConnection(t *testing.T) {
	c, f := newFakePair(t, Handlers{})
	defer stopFake(c, f)
	go func() {
		buf := make([]byte, 8)
		_, _ = io.ReadFull(f.conn, buf) // read part of the frame, then stop reading
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := c.Evaluate(ctx, "x = 1", 0, EvalContextRepl)
	if err == nil || !strings.Contains(err.Error(), "partial write") {
		t.Fatalf("err = %v, want a partial-write error", err)
	}
}

// shortConn accepts all but one byte of every write and reports no error.
type shortConn struct {
	net.Conn
	closed bool
}

func (s *shortConn) Write(p []byte) (int, error) { return len(p) - 1, nil }
func (s *shortConn) Close() error                { s.closed = true; return s.Conn.Close() }

// A short write with a nil error is still a partial write: the stream is corrupt, so the
// connection is closed.
func TestShortWriteWithoutErrorClosesTheConnection(t *testing.T) {
	ours, theirs := net.Pipe()
	defer theirs.Close()
	sc := &shortConn{Conn: ours}
	c := newClient("short", sc, Handlers{})
	err := c.writeCtx(context.Background(), Request{Seq: 1, Type: TypeRequest, Command: "threads"})
	if !errors.Is(err, io.ErrShortWrite) || !sc.closed {
		t.Fatalf("err = %v closed = %v, want io.ErrShortWrite and a closed connection", err, sc.closed)
	}
}

// TestStopIsBoundedAndReleasesGoroutinesWhenAdapterIgnoresDisconnect pins the
// quit contract: stopDebugSession runs synchronously on the way out of Run, so a
// Stop that waits on an adapter which never answers (or never reads) is the
// editor refusing to quit. It must return within a bound and leave no goroutine
// of its own behind.
func TestStopIsBoundedAndReleasesGoroutinesWhenAdapterIgnoresDisconnect(t *testing.T) {
	base := runtime.NumGoroutine()
	clientEnd, adapterEnd := net.Pipe()
	defer adapterEnd.Close()
	c := StartConn("fake", clientEnd, Handlers{})

	// The adapter end is never read: net.Pipe is unbuffered, so the polite
	// disconnect write blocks and no answer can ever arrive.
	start := time.Now()
	done := make(chan struct{})
	go func() { c.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3*disconnectTimeout + time.Second):
		t.Fatal("Stop did not return against an adapter that ignores disconnect")
	}
	if d := time.Since(start); d > 3*disconnectTimeout {
		t.Fatalf("Stop took %v, want a bounded wait", d)
	}

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > base+1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base+1 {
		buf := make([]byte, 1<<16)
		t.Fatalf("goroutines after Stop = %d, baseline %d\n%s", n, base, buf[:runtime.Stack(buf, true)])
	}
}
