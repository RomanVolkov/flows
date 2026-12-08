package host

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creack/pty"
)

func testSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "h.sock")
}

func TestPersistIdentityAndVerifyProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	workDir := t.TempDir()
	sock := testSocketPath(t)

	h, err := Start(ctx, Config{
		SessionID:  "sess-1",
		AttemptID:  "att-1",
		StateDir:   stateDir,
		SocketPath: sock,
		WorkDir:    workDir,
		Command:    "/bin/sh",
		Args:       []string{"-c", "pwd; sleep 2"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Close()

	if err := h.WaitCheckoutReady(ctx); err != nil {
		t.Fatalf("WaitCheckoutReady: %v", err)
	}

	rec, err := LoadRecord(stateDir)
	if err != nil {
		t.Fatalf("LoadRecord: %v", err)
	}
	if rec.HostID == "" || rec.StartNonce == "" {
		t.Fatalf("expected non-empty host_id and start_nonce, got %+v", rec)
	}
	if rec.Child.PID <= 0 || rec.Child.PGID <= 0 || rec.Child.BirthNano <= 0 {
		t.Fatalf("expected persisted child identity, got %+v", rec.Child)
	}
	if rec.WorkDir != workDir {
		t.Fatalf("workdir = %q, want %q", rec.WorkDir, workDir)
	}
	if err := VerifyProcess(rec.Child); err != nil {
		t.Fatalf("VerifyProcess(child): %v", err)
	}

	// Mutated birth time must fail verification (PID reuse fence).
	bad := rec.Child
	bad.BirthNano++
	if err := VerifyProcess(bad); !errors.Is(err, ErrProcessMismatch) {
		t.Fatalf("expected ErrProcessMismatch, got %v", err)
	}

	if err := h.RequestStop(500 * time.Millisecond); err != nil {
		t.Fatalf("RequestStop: %v", err)
	}
	final := h.Wait()
	if final.Status != "exited" {
		t.Fatalf("status = %q, want exited", final.Status)
	}
}

func TestRejectUnsupportedAttachMethod(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sock := testSocketPath(t)
	h, err := Start(ctx, Config{
		SessionID:  "sess-method",
		AttemptID:  "att-method",
		StateDir:   t.TempDir(),
		SocketPath: sock,
		Command:    "/bin/sh",
		Args:       []string{"-c", "sleep 2"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		_ = h.RequestStop(200 * time.Millisecond)
		_ = h.Close()
	}()

	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		},
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequestWithContext(ctx, method, "http://flows.local/v1/sessions/sess-method/attach", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("%s request: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 405", method, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != http.MethodGet {
			t.Fatalf("Allow = %q, want GET", got)
		}
	}
}

func TestInitialLateAttachTwoObserversAndResize(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sock := testSocketPath(t)
	h, err := Start(ctx, Config{
		SessionID:     "sess-obs",
		AttemptID:     "att-obs",
		StateDir:      t.TempDir(),
		SocketPath:    sock,
		Command:       "/bin/sh",
		Args:          []string{"-c", "stty -echo; echo READY; while IFS= read -r line; do echo GOT:$line; [ \"$line\" = \"quit\" ] && break; done"},
		InitialPrompt: "hello-initial",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Close()

	// Wait briefly for initial output to enter scrollback before first attach (late attach).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.Record().StreamSeq > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	c1, err := DialAttach(ctx, sock, "sess-obs", AttachOptions{ClientID: "c1"})
	if err != nil {
		t.Fatalf("DialAttach c1: %v", err)
	}
	defer c1.Close()

	var c1Buf bytes.Buffer
	var c1Owner InputOwnerEvent
	for {
		f, err := c1.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("c1 ReadFrame: %v", err)
		}
		if f.Kind == FrameOutput {
			c1Buf.Write(f.Payload)
		} else if f.Kind == FrameInputOwner {
			_ = json.Unmarshal(f.Payload, &c1Owner)
			break
		}
	}
	if c1Owner.OwnerID != "c1" {
		t.Fatalf("expected c1 as input owner, got %+v", c1Owner)
	}

	// Second observer attaches; must not steal input ownership.
	c2, err := DialAttach(ctx, sock, "sess-obs", AttachOptions{ClientID: "c2"})
	if err != nil {
		t.Fatalf("DialAttach c2: %v", err)
	}
	defer c2.Close()

	var c2Owner InputOwnerEvent
	for {
		f, err := c2.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("c2 ReadFrame: %v", err)
		}
		if f.Kind == FrameInputOwner {
			_ = json.Unmarshal(f.Payload, &c2Owner)
			break
		}
	}
	if c2Owner.OwnerID != "c1" {
		t.Fatalf("expected c1 to remain owner for c2, got %+v", c2Owner)
	}

	// Non-owner c2 sending input must be fenced.
	if err := c2.WriteInput(ctx, []byte("from-c2\n")); err != nil {
		t.Fatalf("c2 WriteInput: %v", err)
	}
	var fenced bool
	for range 5 {
		f, err := c2.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("c2 ReadFrame fence: %v", err)
		}
		if f.Kind == FrameControl {
			var ctrl ControlMessage
			if json.Unmarshal(f.Payload, &ctrl) == nil && ctrl.Type == "fenced" && ctrl.Reason == "not_input_owner" {
				fenced = true
				break
			}
		}
	}
	if !fenced {
		t.Fatalf("expected c2 input to be fenced")
	}

	// Stale epoch client must be fenced immediately.
	if stale, err := DialAttach(ctx, sock, "sess-obs", AttachOptions{ClientID: "stale", Epoch: 0}); err == nil {
		stale.Close()
	}
	if staleEpoch, err := DialAttach(ctx, sock, "sess-obs", AttachOptions{ClientID: "stale-nonce", Nonce: "wrong-nonce"}); err == nil {
		f, err := staleEpoch.ReadFrame(ctx)
		staleEpoch.Close()
		if err != nil || f.Kind != FrameControl {
			t.Fatalf("expected fenced control frame for stale nonce, got err=%v frame=%+v", err, f)
		}
	}

	// Owner c1 resizes PTY and sends quit.
	if err := c1.SendResize(ctx, 110, 35, 0, 0); err != nil {
		t.Fatalf("c1 SendResize: %v", err)
	}
	if err := c1.WriteInput(ctx, []byte("quit\n")); err != nil {
		t.Fatalf("c1 WriteInput: %v", err)
	}

	// Both c1 and c2 should observe exit.
	waitExit := func(c *AttachConn, name string) {
		for {
			f, err := c.ReadFrame(ctx)
			if err != nil {
				t.Fatalf("%s ReadFrame waiting exit: %v", name, err)
			}
			if f.Kind == FrameExit {
				return
			}
		}
	}
	waitExit(c1, "c1")
	waitExit(c2, "c2")

	rec := h.Wait()
	if rec.Cols != 110 || rec.Rows != 35 {
		t.Fatalf("persisted dimensions = %dx%d, want 110x35", rec.Cols, rec.Rows)
	}
	if !strings.Contains(c1Buf.String(), "GOT:hello-initial") && !strings.Contains(c1Buf.String(), "READY") {
		t.Fatalf("expected replayed output in c1, got %q", c1Buf.String())
	}
}

func TestAttachTTYFullScreenAndExitBeforeAttach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Part 1: Full-screen alt-screen program via AttachTTY over a real PTY pair.
	sock1 := testSocketPath(t)
	h1, err := Start(ctx, Config{
		SessionID:  "sess-tty",
		AttemptID:  "att-tty",
		StateDir:   t.TempDir(),
		SocketPath: sock1,
		Command:    "/bin/sh",
		Args:       []string{"-c", "printf '\\033[?1049hFULLSCREEN'; IFS= read -r _; printf '\\033[?1049l'; exit 0"},
	})
	if err != nil {
		t.Fatalf("Start h1: %v", err)
	}
	defer h1.Close()

	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	_ = pty.Setsize(master, &pty.Winsize{Cols: 90, Rows: 30})

	var ttyOut bytes.Buffer
	var outMu sync.Mutex
	gotScreen := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				outMu.Lock()
				ttyOut.Write(buf[:n])
				has := strings.Contains(ttyOut.String(), "FULLSCREEN")
				outMu.Unlock()
				if has {
					select {
					case <-gotScreen:
					default:
						close(gotScreen)
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	attachDone := make(chan error, 1)
	go func() {
		attachDone <- AttachTTY(ctx, sock1, "sess-tty", slave, slave)
	}()
	select {
	case <-gotScreen:
		_, _ = master.Write([]byte("\n"))
	case <-time.After(2 * time.Second):
		outMu.Lock()
		t.Fatalf("expected FULLSCREEN in AttachTTY output, got %q", ttyOut.String())
		outMu.Unlock()
	}
	if err := <-attachDone; err != nil {
		t.Fatalf("AttachTTY: %v", err)
	}

	// Part 2: Terminal exits BEFORE first attachment.
	sock2 := testSocketPath(t)
	stateDir2 := t.TempDir()
	h2, err := Start(ctx, Config{
		SessionID:  "sess-exited",
		AttemptID:  "att-exited",
		StateDir:   stateDir2,
		SocketPath: sock2,
		Command:    "/bin/sh",
		Args:       []string{"-c", "echo EARLY_EXIT; exit 7"},
	})
	if err != nil {
		t.Fatalf("Start h2: %v", err)
	}
	defer h2.Close()

	rec2 := h2.Wait()
	if rec2.ExitCode == nil || *rec2.ExitCode != 7 {
		t.Fatalf("expected exit code 7, got %+v", rec2.ExitCode)
	}
	if _, err := os.Stat(filepath.Join(stateDir2, "exit.json")); err != nil {
		t.Fatalf("expected exit.json persisted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir2, "snapshot.bin")); err != nil {
		t.Fatalf("expected snapshot.bin persisted: %v", err)
	}

	c, err := DialAttach(ctx, sock2, "sess-exited", AttachOptions{})
	if err != nil {
		t.Fatalf("DialAttach after exit: %v", err)
	}
	defer c.Close()

	var replayed bytes.Buffer
	var gotExit *ExitEvent
	for {
		f, err := c.ReadFrame(ctx)
		if err != nil {
			break
		}
		switch f.Kind {
		case FrameOutput:
			replayed.Write(f.Payload)
		case FrameExit:
			var evt ExitEvent
			if err := json.Unmarshal(f.Payload, &evt); err == nil {
				gotExit = &evt
			}
		}
		if gotExit != nil {
			break
		}
	}
	if gotExit == nil || gotExit.ExitCode != 7 {
		t.Fatalf("expected FrameExit with code 7, got %+v", gotExit)
	}
	if !strings.Contains(replayed.String(), "EARLY_EXIT") {
		t.Fatalf("expected EARLY_EXIT in late replay, got %q", replayed.String())
	}
}

func TestCompletionOutboxPersistenceAndErrors(t *testing.T) {
	stateDir := t.TempDir()
	ob, err := NewOutbox(stateDir, "att-outbox")
	if err != nil {
		t.Fatalf("NewOutbox: %v", err)
	}

	receipt, err := ob.Capture("evt-1", "succeeded", []byte(`{"ok":true}`), []ArtifactInput{
		{Name: "summary.txt", Kind: "summary", Data: []byte("all green")},
	})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if receipt.EventID != "evt-1" || receipt.Digest == "" {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}

	// Re-open outbox from disk (simulating host exit + restart) and verify pending record + artifact.
	ob2, err := NewOutbox(stateDir, "att-outbox")
	if err != nil {
		t.Fatalf("NewOutbox reopen: %v", err)
	}
	pending, err := ob2.Pending()
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending) != 1 || pending[0].EventID != "evt-1" || len(pending[0].Artifacts) != 1 {
		t.Fatalf("unexpected pending records: %+v", pending)
	}
	artData, err := os.ReadFile(filepath.Join(stateDir, "attempts", "att-outbox", pending[0].Artifacts[0].RelativePath))
	if err != nil || string(artData) != "all green" {
		t.Fatalf("artifact read = %q, err=%v", string(artData), err)
	}

	if err := ob2.MarkDelivered("evt-1"); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	pendingAfter, err := ob2.Pending()
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("expected 0 pending after delivery, got %d (err=%v)", len(pendingAfter), err)
	}

	// Invalid artifact path must fail with storage error and not write outbox record.
	if _, err := ob2.Capture("evt-bad", "succeeded", []byte(`{}`), []ArtifactInput{
		{Name: "../escape.txt", Kind: "bad", Data: []byte("nope")},
	}); err == nil {
		t.Fatalf("expected error for escaping artifact name")
	}
}

type bufferedScreen struct {
	pending []byte
}

func (s *bufferedScreen) Feed(data []byte, _ *os.File) {
	s.pending = append(s.pending, data...)
}
func (s *bufferedScreen) Resize(pty.Winsize) error { return nil }
func (s *bufferedScreen) Replay() ([]byte, error)  { return nil, nil }
func (s *bufferedScreen) RenderFrame(bool) ([]byte, error) {
	data := s.pending
	s.pending = nil
	return data, nil
}

func TestScreenPumpCoalescesOutputForCanvasClients(t *testing.T) {
	canvas := &attachObserver{out: make(chan Frame, 4), screenOnly: true}
	raw := &attachObserver{out: make(chan Frame, 4)}
	h := &Host{
		cfg: Config{State: &bufferedScreen{}}, done: make(chan struct{}), screenWake: make(chan struct{}, 1),
		observers: map[string]*attachObserver{"canvas": canvas, "raw": raw},
	}
	defer close(h.done)

	h.publishOutput([]byte("one"))
	h.publishOutput([]byte("two"))
	for _, want := range []string{"one", "two"} {
		if f := <-raw.out; f.Kind != FrameOutput || string(f.Payload) != want {
			t.Fatalf("raw client received %+v; want output %q", f, want)
		}
	}
	go h.pumpScreen()
	for _, observer := range []*attachObserver{canvas, raw} {
		select {
		case f := <-observer.out:
			if f.Kind != FrameScreen || f.Seq != 6 || string(f.Payload) != "onetwo" {
				t.Fatalf("received %+v; want a screen frame containing both writes", f)
			}
		case <-time.After(time.Second):
			t.Fatal("screen pump failed to flush pending output")
		}
	}
}

type fakeSnapshotState struct {
	mu           sync.Mutex
	buf          bytes.Buffer
	scrolled     int
	snapshotData []byte
	snapshotErr  error
	replayErr    error
}

func (s *fakeSnapshotState) Feed(data []byte, _ *os.File) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(data)
}

func (s *fakeSnapshotState) Resize(pty.Winsize) error { return nil }

func (s *fakeSnapshotState) Replay() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayErr != nil {
		return nil, s.replayErr
	}
	return append([]byte(nil), s.buf.Bytes()...), nil
}

func (s *fakeSnapshotState) SnapshotFrame() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.snapshotData...), s.snapshotErr
}

func (s *fakeSnapshotState) ScrolledRows() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scrolled
}

func (s *fakeSnapshotState) SetScrolledRows(rows int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rows < 0 {
		rows = 0
	}
	s.scrolled = rows
	return nil
}

func TestRawAndFallbackReplayWithScrolledAndMalformedSnapshots(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	state := &fakeSnapshotState{
		scrolled:     17,
		snapshotData: []byte(`{"full":true,"cols":80,"rows":24,"fg":1,"bg":0,"cursor":{"x":0,"y":0,"visible":true,"style":"block"},"lines":[]}`),
	}
	sock := testSocketPath(t)
	h, err := Start(ctx, Config{
		SessionID:  "sess-replay-modes",
		AttemptID:  "att-replay-modes",
		StateDir:   t.TempDir(),
		SocketPath: sock,
		Command:    "/bin/sh",
		Args:       []string{"-c", "echo REPLAY_LINE; sleep 2"},
		State:      state,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		_ = h.RequestStop(200 * time.Millisecond)
		_ = h.Close()
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.Record().StreamSeq > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 1. Raw attach (ScreenOnly=false) must receive FrameOutput and scrolled Rows in replay_end, NOT FrameScreen.
	rawClient, err := DialAttach(ctx, sock, "sess-replay-modes", AttachOptions{ClientID: "raw-1"})
	if err != nil {
		t.Fatalf("DialAttach raw: %v", err)
	}
	var gotOutput bytes.Buffer
	var gotReplayEnd ControlMessage
	for {
		f, err := rawClient.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("raw ReadFrame: %v", err)
		}
		if f.Kind == FrameScreen {
			t.Fatalf("raw attach unexpectedly received FrameScreen")
		}
		if f.Kind == FrameOutput {
			gotOutput.Write(f.Payload)
		}
		if f.Kind == FrameControl {
			var ctrl ControlMessage
			if json.Unmarshal(f.Payload, &ctrl) == nil && ctrl.Type == "replay_end" {
				gotReplayEnd = ctrl
				break
			}
		}
	}
	rawClient.Close()
	if !strings.Contains(gotOutput.String(), "REPLAY_LINE") {
		t.Fatalf("raw replay missing REPLAY_LINE, got %q", gotOutput.String())
	}
	if gotReplayEnd.Rows != 17 {
		t.Fatalf("replay_end rows = %d, want 17", gotReplayEnd.Rows)
	}

	// 2. ScreenOnly attach with malformed snapshot JSON must fall back to FrameOutput replay.
	state.mu.Lock()
	state.snapshotData = []byte(`{"full":true,`)
	state.mu.Unlock()
	malformedClient, err := DialAttach(ctx, sock, "sess-replay-modes", AttachOptions{ClientID: "screen-bad", ScreenOnly: true})
	if err != nil {
		t.Fatalf("DialAttach malformed screen: %v", err)
	}
	gotOutput.Reset()
	for {
		f, err := malformedClient.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("malformed ReadFrame: %v", err)
		}
		if f.Kind == FrameScreen {
			t.Fatalf("malformed snapshot must not be sent as FrameScreen")
		}
		if f.Kind == FrameOutput {
			gotOutput.Write(f.Payload)
		}
		if f.Kind == FrameControl {
			var ctrl ControlMessage
			if json.Unmarshal(f.Payload, &ctrl) == nil && ctrl.Type == "replay_end" {
				break
			}
		}
	}
	malformedClient.Close()
	if !strings.Contains(gotOutput.String(), "REPLAY_LINE") {
		t.Fatalf("fallback replay after malformed snapshot missing REPLAY_LINE, got %q", gotOutput.String())
	}

	// 3. ScreenOnly attach with unavailable snapshot and unavailable Replay() must fall back to h.scrollback.
	state.mu.Lock()
	state.snapshotData = nil
	state.snapshotErr = errors.New("snapshot unavailable")
	state.replayErr = errors.New("replay unavailable")
	state.mu.Unlock()
	fallbackClient, err := DialAttach(ctx, sock, "sess-replay-modes", AttachOptions{ClientID: "screen-err", ScreenOnly: true})
	if err != nil {
		t.Fatalf("DialAttach unavailable snapshot: %v", err)
	}
	defer fallbackClient.Close()
	gotOutput.Reset()
	for {
		f, err := fallbackClient.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("fallback ReadFrame: %v", err)
		}
		if f.Kind == FrameOutput {
			gotOutput.Write(f.Payload)
		}
		if f.Kind == FrameControl {
			var ctrl ControlMessage
			if json.Unmarshal(f.Payload, &ctrl) == nil && ctrl.Type == "replay_end" {
				break
			}
		}
	}
	if !strings.Contains(gotOutput.String(), "REPLAY_LINE") {
		t.Fatalf("fallback replay from scrollback missing REPLAY_LINE, got %q", gotOutput.String())
	}
}

func TestAttachNativeOwnershipScrollSyncAndDetach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	state := &fakeSnapshotState{scrolled: 9}
	sock := testSocketPath(t)
	h, err := Start(ctx, Config{
		SessionID:  "sess-native",
		AttemptID:  "att-native",
		StateDir:   t.TempDir(),
		SocketPath: sock,
		Command:    "/bin/sh",
		Args:       []string{"-c", "stty -echo; echo NATIVE_READY; while IFS= read -r line; do echo SAW:$line; [ \"$line\" = \"bye\" ] && break; done"},
		State:      state,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		_ = h.RequestStop(200 * time.Millisecond)
		_ = h.Close()
	}()

	// Hold input ownership with c1 so native attach starts as non-owner.
	c1, err := DialAttach(ctx, sock, "sess-native", AttachOptions{ClientID: "owner-1"})
	if err != nil {
		t.Fatalf("DialAttach owner-1: %v", err)
	}
	for {
		f, err := c1.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("c1 ReadFrame: %v", err)
		}
		if f.Kind == FrameInputOwner {
			break
		}
	}

	ctlSock := testSocketPath(t)
	ctlListener, err := net.ListenUnix("unix", &net.UnixAddr{Name: ctlSock, Net: "unix"})
	if err != nil {
		t.Fatalf("listen ctl: %v", err)
	}
	defer ctlListener.Close()

	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	_ = pty.Setsize(master, &pty.Winsize{Cols: 96, Rows: 32})

	var ptyBuf bytes.Buffer
	var ptyMu sync.Mutex
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if bytes.Contains(chunk, []byte("\x1b[5n")) {
					_, _ = master.Write([]byte("\x1b[0n"))
				}
				ptyMu.Lock()
				ptyBuf.Write(chunk)
				ptyMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	nativeErr := make(chan error, 1)
	go func() {
		nativeErr <- AttachNative(ctx, sock, "sess-native", slave, slave, NativeAttachOptions{
			ClientID:      "native-2",
			ControlSocket: ctlSock,
		})
	}()

	ctlConn, err := ctlListener.Accept()
	if err != nil {
		t.Fatalf("accept ctl: %v", err)
	}
	defer ctlConn.Close()

	events := make(chan nativeControlEvent, 16)
	go func() {
		sc := bufio.NewScanner(ctlConn)
		for sc.Scan() {
			var evt nativeControlEvent
			if json.Unmarshal(sc.Bytes(), &evt) == nil {
				events <- evt
			}
		}
	}()

	var gotReady, gotNonOwner bool
	deadline := time.After(3 * time.Second)
	for !(gotReady && gotNonOwner) {
		select {
		case evt := <-events:
			if evt.Type == "ready" {
				if evt.Scrolled != 9 {
					t.Fatalf("ready scrolled = %d, want 9", evt.Scrolled)
				}
				gotReady = true
			} else if evt.Type == "input_owner" && !evt.IsOwner && evt.OwnerID == "owner-1" {
				gotNonOwner = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ready and initial input_owner (ready=%v nonOwner=%v)", gotReady, gotNonOwner)
		}
	}

	// Non-owner input written into native PTY must NOT reach host child.
	_, _ = master.Write([]byte("blocked\n"))
	time.Sleep(150 * time.Millisecond)
	ptyMu.Lock()
	if strings.Contains(ptyBuf.String(), "SAW:blocked") {
		ptyMu.Unlock()
		t.Fatalf("non-owner native input reached child PTY")
	}
	ptyMu.Unlock()

	// Release owner-1, then claim input from native control channel.
	c1.Close()
	_, _ = ctlConn.Write([]byte("{\"type\":\"claim_input\"}\n"))
	_, _ = ctlConn.Write([]byte("{\"type\":\"scroll_offset\",\"rows\":4}\n"))

	var becameOwner bool
	deadline = time.After(3 * time.Second)
	for !becameOwner {
		select {
		case evt := <-events:
			if evt.Type == "input_owner" && evt.IsOwner && evt.OwnerID == "native-2" {
				becameOwner = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for native-2 to become input owner")
		}
	}

	// Now input must reach child PTY and resize must have updated host dimensions.
	_, _ = master.Write([]byte("bye\n"))
	var gotExit bool
	deadline = time.After(3 * time.Second)
	for !gotExit {
		select {
		case evt := <-events:
			if evt.Type == "exit" {
				gotExit = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for exit event after owner input")
		}
	}
	if err := <-nativeErr; err != nil {
		t.Fatalf("AttachNative returned error: %v", err)
	}
	rec := h.Wait()
	if rec.Cols != 96 || rec.Rows != 32 {
		t.Fatalf("host size after owner claim = %dx%d, want 96x32", rec.Cols, rec.Rows)
	}
	if got := state.ScrolledRows(); got != 4 {
		t.Fatalf("host ScrolledRows = %d, want 4", got)
	}
	ptyMu.Lock()
	out := ptyBuf.String()
	ptyMu.Unlock()
	if !strings.Contains(out, "SAW:bye") {
		t.Fatalf("expected SAW:bye in native PTY output, got %q", out)
	}
}

type countingSnapshotState struct {
	mu           sync.Mutex
	buf          bytes.Buffer
	snapshotData []byte
	snapshotErr  error
	calls        int
}

func (s *countingSnapshotState) Feed(data []byte, _ *os.File) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(data)
}

func (s *countingSnapshotState) Resize(pty.Winsize) error { return nil }

func (s *countingSnapshotState) Replay() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.buf.Bytes()...), nil
}

func (s *countingSnapshotState) SnapshotFrame() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.snapshotErr != nil {
		return nil, s.snapshotErr
	}
	return append([]byte(nil), s.snapshotData...), nil
}

func (s *countingSnapshotState) setSnapshot(data []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshotData = append([]byte(nil), data...)
	s.snapshotErr = err
}

func (s *countingSnapshotState) snapshotCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func readOutputUntil(t *testing.T, ctx context.Context, conn *AttachConn, want string) {
	t.Helper()
	var buf bytes.Buffer
	for {
		f, err := conn.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("ReadFrame waiting for %q (got %q): %v", want, buf.String(), err)
		}
		if f.Kind == FrameOutput {
			buf.Write(f.Payload)
			if strings.Contains(buf.String(), want) {
				return
			}
		}
	}
}

func waitPendingFrame(t *testing.T, w *screenWriter, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if string(w.pendingCopy()) == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("pending screen frame = %q, want %q", string(w.pendingCopy()), want)
}

func waitScreenFrozen(t *testing.T, h *Host) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		frozen := h.screenFrozen
		h.mu.Unlock()
		if frozen {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for host to freeze screen captures for exit drain")
}

func TestScreenPersistenceBlockedWriterAllowsLiveTrafficAndCoalescesPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	sock := testSocketPath(t)
	state := &countingSnapshotState{snapshotData: []byte(`{"frame":1}`)}

	firstStarted := make(chan struct{})
	unblockFirst := make(chan struct{})
	writeDone := make(chan string, 8)
	var startOnce sync.Once

	h, err := Start(ctx, Config{
		SessionID:             "sess-blocked-screen",
		AttemptID:             "att-blocked-screen",
		StateDir:              stateDir,
		SocketPath:            sock,
		Command:               "/bin/sh",
		Args:                  []string{"-c", "stty -echo; echo READY; while IFS= read -r line; do echo ECHO:$line; [ \"$line\" = \"quit\" ] && break; done"},
		State:                 state,
		screenPersistInterval: 5 * time.Millisecond,
		screenWrite: func(path string, data []byte, perm os.FileMode) error {
			payload := string(data)
			first := false
			startOnce.Do(func() {
				first = true
				close(firstStarted)
			})
			if first {
				select {
				case <-unblockFirst:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			err := writeFileAtomic(path, data, perm)
			writeDone <- payload
			return err
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		select {
		case <-unblockFirst:
		default:
			close(unblockFirst)
		}
		_ = h.RequestStop(500 * time.Millisecond)
		_ = h.Close()
	}()

	raw, err := DialAttach(ctx, sock, "sess-blocked-screen", AttachOptions{ClientID: "raw-1"})
	if err != nil {
		t.Fatalf("DialAttach: %v", err)
	}
	defer raw.Close()

	// Wait until attach is ready and the first periodic preview write is blocked in flight.
	for {
		f, err := raw.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("ReadFrame handshake: %v", err)
		}
		if f.Kind == FrameInputOwner {
			break
		}
	}
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first preview write to start")
	}

	// While write #1 is blocked, host input and raw attachment output must continue unimpeded.
	if err := raw.WriteInput(ctx, []byte("ping\n")); err != nil {
		t.Fatalf("WriteInput while write blocked: %v", err)
	}
	readOutputUntil(t, ctx, raw, "ECHO:ping")

	// Queue multiple newer previews while write #1 is still blocked; the newest pending frame must win.
	state.setSnapshot([]byte(`{"frame":2}`), nil)
	if err := raw.WriteInput(ctx, []byte("step2\n")); err != nil {
		t.Fatalf("WriteInput step2: %v", err)
	}
	readOutputUntil(t, ctx, raw, "ECHO:step2")
	waitPendingFrame(t, h.screenWriter, `{"frame":2}`)

	state.setSnapshot([]byte(`{"frame":3}`), nil)
	if err := raw.WriteInput(ctx, []byte("step3\n")); err != nil {
		t.Fatalf("WriteInput step3: %v", err)
	}
	readOutputUntil(t, ctx, raw, "ECHO:step3")
	waitPendingFrame(t, h.screenWriter, `{"frame":3}`)

	state.setSnapshot([]byte(`{"frame":4}`), nil)
	if err := raw.WriteInput(ctx, []byte("step4\n")); err != nil {
		t.Fatalf("WriteInput step4: %v", err)
	}
	readOutputUntil(t, ctx, raw, "ECHO:step4")
	waitPendingFrame(t, h.screenWriter, `{"frame":4}`)

	// Unblock write #1 and verify write #1 and then only the newest pending frame ({"frame":4}) are persisted.
	close(unblockFirst)
	got1 := <-writeDone
	got2 := <-writeDone
	if got1 != `{"frame":1}` {
		t.Fatalf("first persisted frame = %q, want {\"frame\":1}", got1)
	}
	if got2 != `{"frame":4}` {
		t.Fatalf("second persisted frame = %q, want {\"frame\":4}", got2)
	}
	onDisk, err := os.ReadFile(filepath.Join(stateDir, "screen.json"))
	if err != nil {
		t.Fatalf("ReadFile screen.json: %v", err)
	}
	if string(onDisk) != `{"frame":4}` {
		t.Fatalf("screen.json on disk = %q, want {\"frame\":4}", string(onDisk))
	}

	if err := raw.WriteInput(ctx, []byte("quit\n")); err != nil {
		t.Fatalf("WriteInput quit: %v", err)
	}
	h.Wait()
}

func TestScreenCaptureRateLimitedWhileDiskWriteBlocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	sock := testSocketPath(t)
	state := &countingSnapshotState{snapshotData: []byte(`{"frame":1}`)}

	firstStarted := make(chan struct{})
	unblockFirst := make(chan struct{})
	var startOnce sync.Once

	h, err := Start(ctx, Config{
		SessionID:             "sess-rate-limit",
		AttemptID:             "att-rate-limit",
		StateDir:              stateDir,
		SocketPath:            sock,
		Command:               "/bin/sh",
		Args:                  []string{"-c", "stty -echo; echo READY; while IFS= read -r line; do echo ECHO:$line; [ \"$line\" = \"quit\" ] && break; done"},
		State:                 state,
		screenPersistInterval: time.Hour,
		screenWrite: func(path string, data []byte, perm os.FileMode) error {
			first := false
			startOnce.Do(func() {
				first = true
				close(firstStarted)
			})
			if first {
				select {
				case <-unblockFirst:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return writeFileAtomic(path, data, perm)
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		select {
		case <-unblockFirst:
		default:
			close(unblockFirst)
		}
		_ = h.RequestStop(500 * time.Millisecond)
		_ = h.Close()
	}()

	raw, err := DialAttach(ctx, sock, "sess-rate-limit", AttachOptions{ClientID: "raw-1"})
	if err != nil {
		t.Fatalf("DialAttach: %v", err)
	}
	defer raw.Close()
	for {
		f, err := raw.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("ReadFrame handshake: %v", err)
		}
		if f.Kind == FrameInputOwner {
			break
		}
	}

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first preview write to start")
	}

	// Produce repeated output across several 16ms pumpScreen ticks while write #1 is blocked.
	for _, msg := range []string{"a", "b", "c"} {
		if err := raw.WriteInput(ctx, []byte(msg+"\n")); err != nil {
			t.Fatalf("WriteInput %s: %v", msg, err)
		}
		readOutputUntil(t, ctx, raw, "ECHO:"+msg)
		time.Sleep(25 * time.Millisecond)
	}

	if calls := state.snapshotCalls(); calls != 1 {
		t.Fatalf("SnapshotFrame calls while write blocked = %d, want 1", calls)
	}

	close(unblockFirst)
	if err := raw.WriteInput(ctx, []byte("quit\n")); err != nil {
		t.Fatalf("WriteInput quit: %v", err)
	}
	h.Wait()
}

func TestScreenPersistenceExitWithOlderWriteInFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	sock := testSocketPath(t)
	state := &countingSnapshotState{snapshotData: []byte(`{"frame":"old-in-flight"}`)}

	firstStarted := make(chan struct{})
	unblockFirst := make(chan struct{})
	var startOnce sync.Once
	var writesMu sync.Mutex
	var writes []string
	var finalPersisted atomic.Bool

	h, err := Start(ctx, Config{
		SessionID:             "sess-exit-inflight",
		AttemptID:             "att-exit-inflight",
		StateDir:              stateDir,
		SocketPath:            sock,
		Command:               "/bin/sh",
		Args:                  []string{"-c", "stty -echo; echo READY; while IFS= read -r line; do echo ECHO:$line; [ \"$line\" = \"quit\" ] && break; done"},
		State:                 state,
		screenPersistInterval: 5 * time.Millisecond,
		screenWrite: func(path string, data []byte, perm os.FileMode) error {
			payload := string(data)
			first := false
			startOnce.Do(func() {
				first = true
				close(firstStarted)
			})
			if first {
				select {
				case <-unblockFirst:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			err := writeFileAtomic(path, data, perm)
			writesMu.Lock()
			writes = append(writes, payload)
			writesMu.Unlock()
			if payload == `{"frame":"final"}` {
				finalPersisted.Store(true)
			}
			return err
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		select {
		case <-unblockFirst:
		default:
			close(unblockFirst)
		}
		_ = h.RequestStop(500 * time.Millisecond)
		_ = h.Close()
	}()

	raw, err := DialAttach(ctx, sock, "sess-exit-inflight", AttachOptions{ClientID: "raw-1"})
	if err != nil {
		t.Fatalf("DialAttach: %v", err)
	}
	defer raw.Close()
	for {
		f, err := raw.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("ReadFrame handshake: %v", err)
		}
		if f.Kind == FrameInputOwner {
			break
		}
	}

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight preview write")
	}

	// Queue an intermediate periodic frame while write #1 is still blocked.
	state.setSnapshot([]byte(`{"frame":"superseded"}`), nil)
	if err := raw.WriteInput(ctx, []byte("mid\n")); err != nil {
		t.Fatalf("WriteInput mid: %v", err)
	}
	readOutputUntil(t, ctx, raw, "ECHO:mid")
	waitPendingFrame(t, h.screenWriter, `{"frame":"superseded"}`)

	// Exit the child with the older write still in flight; final frame must replace the pending slot.
	state.setSnapshot([]byte(`{"frame":"final"}`), nil)
	if err := raw.WriteInput(ctx, []byte("quit\n")); err != nil {
		t.Fatalf("WriteInput quit: %v", err)
	}
	waitScreenFrozen(t, h)
	waitPendingFrame(t, h.screenWriter, `{"frame":"final"}`)

	// During the drain (while write #1 is still blocked):
	// 1. PreviewFrame and Preview must remain responsive and serve the final frame/replay.
	previewDone := make(chan []byte, 1)
	go func() {
		previewDone <- h.PreviewFrame()
	}()
	select {
	case got := <-previewDone:
		if string(got) != `{"frame":"final"}` {
			t.Fatalf("PreviewFrame during drain = %q, want {\"frame\":\"final\"}", string(got))
		}
	case <-time.After(time.Second):
		t.Fatal("PreviewFrame blocked while screen writer drained")
	}
	if replay := string(h.Preview()); !strings.Contains(replay, "ECHO:mid") {
		t.Fatalf("Preview replay during drain = %q, want ECHO:mid", replay)
	}

	// 2. Host must not close h.done or broadcast FrameExit before the final write finishes.
	select {
	case <-h.done:
		t.Fatal("host closed lifecycle channel before final screen write finished")
	case <-time.After(50 * time.Millisecond):
	}

	exitObserved := make(chan bool, 1)
	go func() {
		for {
			f, err := raw.ReadFrame(ctx)
			if err != nil {
				exitObserved <- false
				return
			}
			if f.Kind == FrameExit {
				exitObserved <- finalPersisted.Load()
				return
			}
		}
	}()
	select {
	case <-exitObserved:
		t.Fatal("host published FrameExit before final screen write finished")
	case <-time.After(50 * time.Millisecond):
	}

	// Unblock write #1; final write must finish before FrameExit and h.done.
	close(unblockFirst)

	select {
	case persistedBeforeExit := <-exitObserved:
		if !persistedBeforeExit {
			t.Fatal("FrameExit arrived before final screen write completed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FrameExit after unblocking writer")
	}

	rec := h.Wait()
	if rec.Status != "exited" {
		t.Fatalf("final status = %q, want exited", rec.Status)
	}
	select {
	case <-h.screenWriter.done:
	default:
		t.Fatal("screen writer did not terminate before h.Wait returned")
	}

	writesMu.Lock()
	gotWrites := append([]string(nil), writes...)
	writesMu.Unlock()
	if len(gotWrites) != 2 || gotWrites[0] != `{"frame":"old-in-flight"}` || gotWrites[1] != `{"frame":"final"}` {
		t.Fatalf("persisted frames = %v, want [old-in-flight final]", gotWrites)
	}
	onDisk, err := os.ReadFile(filepath.Join(stateDir, "screen.json"))
	if err != nil {
		t.Fatalf("ReadFile screen.json: %v", err)
	}
	if string(onDisk) != `{"frame":"final"}` {
		t.Fatalf("screen.json on disk = %q, want {\"frame\":\"final\"}", string(onDisk))
	}
}

func TestScreenPersistenceFinalCaptureFallbackAndWriteErrors(t *testing.T) {
	t.Run("fallback to saved preview when final capture fails", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		stateDir := t.TempDir()
		sock := testSocketPath(t)
		state := &countingSnapshotState{snapshotData: []byte(`{"frame":"saved"}`)}
		saved := make(chan struct{}, 1)

		h, err := Start(ctx, Config{
			SessionID:             "sess-fallback",
			AttemptID:             "att-fallback",
			StateDir:              stateDir,
			SocketPath:            sock,
			Command:               "/bin/sh",
			Args:                  []string{"-c", "stty -echo; echo READY; IFS= read -r _; exit 0"},
			State:                 state,
			screenPersistInterval: 5 * time.Millisecond,
			screenWrite: func(path string, data []byte, perm os.FileMode) error {
				err := writeFileAtomic(path, data, perm)
				if err == nil {
					select {
					case saved <- struct{}{}:
					default:
					}
				}
				return err
			},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer h.Close()

		select {
		case <-saved:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for initial preview save")
		}

		// Fail final capture; PreviewFrame must fall back to the saved screen.json.
		state.setSnapshot(nil, errors.New("snapshot failed"))
		if err := h.DeliverPrompt("done"); err != nil {
			t.Fatalf("DeliverPrompt: %v", err)
		}
		h.Wait()

		if got := string(h.PreviewFrame()); got != `{"frame":"saved"}` {
			t.Fatalf("PreviewFrame fallback = %q, want {\"frame\":\"saved\"}", got)
		}
	})

	t.Run("shutdown completes and logs when preview writes fail", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var logBuf bytes.Buffer
		var logMu sync.Mutex
		prevOut := log.Writer()
		log.SetOutput(&lockedWriter{mu: &logMu, w: &logBuf})
		t.Cleanup(func() { log.SetOutput(prevOut) })

		stateDir := t.TempDir()
		sock := testSocketPath(t)
		state := &countingSnapshotState{snapshotData: []byte(`{"frame":"first"}`)}
		firstStarted := make(chan struct{})
		unblockFirst := make(chan struct{})
		var startOnce sync.Once
		var attempts atomic.Int32

		h, err := Start(ctx, Config{
			SessionID:             "sess-write-err",
			AttemptID:             "att-write-err",
			StateDir:              stateDir,
			SocketPath:            sock,
			Command:               "/bin/sh",
			Args:                  []string{"-c", "stty -echo; echo READY; IFS= read -r _; exit 0"},
			State:                 state,
			screenPersistInterval: 5 * time.Millisecond,
			screenWrite: func(path string, data []byte, perm os.FileMode) error {
				attempts.Add(1)
				first := false
				startOnce.Do(func() {
					first = true
					close(firstStarted)
				})
				if first {
					select {
					case <-unblockFirst:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return errors.New("disk full")
			},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() {
			select {
			case <-unblockFirst:
			default:
				close(unblockFirst)
			}
			_ = h.Close()
		}()

		select {
		case <-firstStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first failing write")
		}

		state.setSnapshot([]byte(`{"frame":"final-err"}`), nil)
		if err := h.DeliverPrompt("done"); err != nil {
			t.Fatalf("DeliverPrompt: %v", err)
		}
		waitScreenFrozen(t, h)
		waitPendingFrame(t, h.screenWriter, `{"frame":"final-err"}`)

		// Final preview remains accessible during drain even though writes will fail.
		if got := string(h.PreviewFrame()); got != `{"frame":"final-err"}` {
			t.Fatalf("PreviewFrame during failing drain = %q, want {\"frame\":\"final-err\"}", got)
		}

		close(unblockFirst)
		rec := h.Wait()
		if rec.Status != "exited" {
			t.Fatalf("final status = %q, want exited", rec.Status)
		}
		select {
		case <-h.screenWriter.done:
		default:
			t.Fatal("screen writer did not terminate after write failure")
		}
		if attempts.Load() < 2 {
			t.Fatalf("write attempts = %d, want at least 2 (in-flight + final)", attempts.Load())
		}
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(logged, "terminal screen write failed") || !strings.Contains(logged, "disk full") {
			t.Fatalf("host log = %q, want screen write failure details", logged)
		}
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
