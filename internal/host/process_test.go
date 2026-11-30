package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProcessSpecRoundTripUsesOneShotJSON(t *testing.T) {
	cfg := Config{
		SessionID: "sess-process", AttemptID: "att-process", Harness: "codex",
		StateDir: t.TempDir(), SocketPath: testSocketPath(t), WorkDir: t.TempDir(),
		Command: "/bin/sh", Args: []string{"-c", "cat"}, Env: []string{"API_TOKEN=private-value"},
		InitialPrompt: "review this diff", InitialScreen: []byte("terminal-theme"), Cols: 120, Rows: 40,
	}
	var encoded bytes.Buffer
	if err := EncodeProcessSpec(&encoded, cfg); err != nil {
		t.Fatalf("EncodeProcessSpec: %v", err)
	}
	got, err := DecodeProcessSpec(&encoded)
	if err != nil {
		t.Fatalf("DecodeProcessSpec: %v", err)
	}
	if got.SessionID != cfg.SessionID || got.AttemptID != cfg.AttemptID || got.Harness != cfg.Harness ||
		got.StateDir != cfg.StateDir || got.SocketPath != cfg.SocketPath || got.WorkDir != cfg.WorkDir ||
		got.Command != cfg.Command || len(got.Args) != len(cfg.Args) || len(got.Env) != 1 ||
		got.Env[0] != cfg.Env[0] || got.InitialPrompt != cfg.InitialPrompt ||
		!bytes.Equal(got.InitialScreen, cfg.InitialScreen) || got.Cols != cfg.Cols || got.Rows != cfg.Rows {
		t.Fatalf("decoded config differs from original: got %+v", got)
	}
}

func TestDecodeProcessSpecRejectsUnsupportedAndMalformedSpecs(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "unsupported version", data: `{"protocol":99,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock","command":"/bin/cat"}`},
		{name: "missing command", data: `{"protocol":1,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock"}`},
		{name: "invalid environment entry", data: `{"protocol":1,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock","command":"/bin/cat","env":["=bad"]}`},
		{name: "environment entry without value separator", data: `{"protocol":1,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock","command":"/bin/cat","env":["MISSING_EQUALS"]}`},
		{name: "unknown field", data: `{"protocol":1,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock","command":"/bin/cat","secret_file":"/tmp/secret"}`},
		{name: "trailing value", data: `{"protocol":1,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock","command":"/bin/cat"} {}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeProcessSpec(strings.NewReader(test.data)); err == nil {
				t.Fatal("DecodeProcessSpec succeeded for invalid input")
			}
		})
	}
	if _, err := DecodeProcessSpec(strings.NewReader(strings.Repeat("x", maxProcessSpecBytes+1))); err == nil {
		t.Fatal("DecodeProcessSpec accepted an oversized input")
	}
}

func TestProcessAPIClientStatePreviewAndStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := Start(ctx, Config{
		SessionID: "sess-control", AttemptID: "att-control", StateDir: t.TempDir(),
		SocketPath: testSocketPath(t), Command: "/bin/sh",
		Args: []string{"-c", "stty -echo; echo HOST_READY; exec /bin/sleep 30"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && h.Record().StreamSeq == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	client := NewProcessAPIClient(h.cfg.SocketPath, h.cfg.SessionID, h.Record().StartNonce)
	defer client.Close()
	status, err := client.State(ctx)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if status.Protocol != ProcessProtocolVersion || !status.CheckoutReady || status.Record.Host.PID <= 0 {
		t.Fatalf("unexpected state: %+v", status)
	}
	preview, err := client.Preview(ctx)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if !bytes.Contains(preview.Replay, []byte("HOST_READY")) {
		t.Fatalf("preview replay does not contain host output: %q", preview.Replay)
	}
	status, err = client.Command(ctx, ControlRequest{Action: "resize", Cols: 100, Rows: 32})
	if err != nil {
		t.Fatalf("resize command: %v", err)
	}
	if status.Record.Cols != 100 || status.Record.Rows != 32 {
		t.Fatalf("resize not persisted in host state: %+v", status.Record)
	}
	status, err = client.Command(ctx, ControlRequest{Action: "stop", GraceMS: 200})
	if err != nil {
		t.Fatalf("stop command: %v", err)
	}
	if status.Record.Status != "exited" || status.Record.ExitCode == nil {
		t.Fatalf("stop did not persist host exit: %+v", status.Record)
	}
}

func TestProcessAPIRejectsStaleNonce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := Start(ctx, Config{
		SessionID: "sess-nonce", AttemptID: "att-nonce", StateDir: t.TempDir(),
		SocketPath: testSocketPath(t), Command: "/bin/sleep", Args: []string{"30"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		_ = h.RequestStop(200 * time.Millisecond)
		_ = h.Close()
	}()
	client := NewProcessAPIClient(h.cfg.SocketPath, h.cfg.SessionID, "stale-nonce")
	defer client.Close()
	if _, err := client.State(ctx); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("State with stale nonce error = %v, want HTTP 403", err)
	}
}

func TestHostStartupFailureDoesNotLeaveSocket(t *testing.T) {
	stateDir := t.TempDir()
	socket := testSocketPath(t)
	_, err := Start(context.Background(), Config{
		SessionID: "sess-fail", AttemptID: "att-fail", StateDir: stateDir,
		SocketPath: socket, Command: "/does/not/exist",
	})
	if err == nil {
		t.Fatal("Start unexpectedly succeeded")
	}
	if _, statErr := os.Stat(socket); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed start left socket behind: stat error %v", statErr)
	}
}

func TestHostSocketIsPrivateAndRemovedAfterClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	socket := testSocketPath(t)
	h, err := Start(ctx, Config{
		SessionID: "sess-private", AttemptID: "att-private", StateDir: t.TempDir(),
		SocketPath: socket, Command: "/bin/sleep", Args: []string{"30"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	info, err := os.Stat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("host socket mode = %04o, want 0600", info.Mode().Perm())
	}
	if err := h.RequestStop(200 * time.Millisecond); err != nil {
		t.Fatalf("RequestStop: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed host socket still exists: %v", err)
	}
}

func TestProcessCommandRejectsUnsupportedProtocol(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := Start(ctx, Config{
		SessionID: "sess-protocol", AttemptID: "att-protocol", StateDir: t.TempDir(),
		SocketPath: testSocketPath(t), Command: "/bin/sleep", Args: []string{"30"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		_ = h.RequestStop(200 * time.Millisecond)
		_ = h.Close()
	}()

	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", h.cfg.SocketPath)
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://flows.local/v1/sessions/sess-protocol/control/command", strings.NewReader(`{"protocol":99,"action":"interrupt"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Flows-Host-Nonce", h.Record().StartNonce)
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatalf("control request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
}

func TestProcessSpecJSONContainsNoRuntimeTerminalState(t *testing.T) {
	cfg := Config{SessionID: "s", AttemptID: "a", StateDir: t.TempDir(), SocketPath: testSocketPath(t), Command: "/bin/cat"}
	var raw bytes.Buffer
	if err := EncodeProcessSpec(&raw, cfg); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"state", "pty", "server", "socket"} {
		if _, exists := fields[key]; exists {
			t.Errorf("launch spec unexpectedly contains runtime field %q", key)
		}
	}
}
