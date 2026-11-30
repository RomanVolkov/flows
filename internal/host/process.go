package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	ProcessProtocolVersion = 1
	maxProcessSpecBytes    = 2 << 20
)

// ProcessSpec is the one-shot configuration passed to a detached flows-host
// process over stdin. It intentionally is not persisted: Env and InitialPrompt
// may contain credentials or private user input.
type ProcessSpec struct {
	Protocol      int      `json:"protocol"`
	SessionID     string   `json:"session_id"`
	Harness       string   `json:"harness,omitempty"`
	AttemptID     string   `json:"attempt_id"`
	StateDir      string   `json:"state_dir"`
	SocketPath    string   `json:"socket_path"`
	WorkDir       string   `json:"work_dir,omitempty"`
	Command       string   `json:"command"`
	Args          []string `json:"args,omitempty"`
	Env           []string `json:"env,omitempty"`
	InitialPrompt string   `json:"initial_prompt,omitempty"`
	InitialScreen []byte   `json:"initial_screen,omitempty"`
	Cols          uint16   `json:"cols,omitempty"`
	Rows          uint16   `json:"rows,omitempty"`
}

// ProcessSpecForConfig converts the in-process host configuration into the
// serializable launch handoff. Runtime terminal state is created by the host.
func ProcessSpecForConfig(cfg Config) ProcessSpec {
	return ProcessSpec{
		Protocol: ProcessProtocolVersion, SessionID: cfg.SessionID, Harness: cfg.Harness,
		AttemptID: cfg.AttemptID, StateDir: cfg.StateDir, SocketPath: cfg.SocketPath,
		WorkDir: cfg.WorkDir, Command: cfg.Command, Args: append([]string(nil), cfg.Args...),
		Env: append([]string(nil), cfg.Env...), InitialPrompt: cfg.InitialPrompt,
		InitialScreen: append([]byte(nil), cfg.InitialScreen...), Cols: cfg.Cols, Rows: cfg.Rows,
	}
}

// Config validates a process launch handoff and returns a host configuration.
func (s ProcessSpec) Config() (Config, error) {
	if s.Protocol != ProcessProtocolVersion {
		return Config{}, fmt.Errorf("unsupported host process protocol %d", s.Protocol)
	}
	if s.SessionID == "" || s.AttemptID == "" || s.StateDir == "" || s.SocketPath == "" || s.Command == "" {
		return Config{}, errors.New("host process spec requires session_id, attempt_id, state_dir, socket_path, and command")
	}
	for _, entry := range s.Env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" || strings.ContainsRune(name, '\x00') || strings.ContainsRune(value, '\x00') {
			return Config{}, errors.New("host process spec contains an invalid environment entry")
		}
	}
	return Config{
		SessionID: s.SessionID, Harness: s.Harness, AttemptID: s.AttemptID,
		StateDir: s.StateDir, SocketPath: s.SocketPath, WorkDir: s.WorkDir,
		Command: s.Command, Args: append([]string(nil), s.Args...), Env: append([]string(nil), s.Env...),
		InitialPrompt: s.InitialPrompt, InitialScreen: append([]byte(nil), s.InitialScreen...),
		Cols: s.Cols, Rows: s.Rows,
	}, nil
}

// DecodeProcessSpec reads exactly one bounded JSON process specification.
func DecodeProcessSpec(r io.Reader) (Config, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxProcessSpecBytes+1))
	if err != nil {
		return Config{}, fmt.Errorf("read host process spec: %w", err)
	}
	if len(data) > maxProcessSpecBytes {
		return Config{}, errors.New("host process spec exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var spec ProcessSpec
	if err := decoder.Decode(&spec); err != nil {
		return Config{}, fmt.Errorf("decode host process spec: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			return Config{}, errors.New("host process spec must contain one JSON value")
		}
		return Config{}, fmt.Errorf("decode host process spec trailer: %w", err)
	}
	return spec.Config()
}

// EncodeProcessSpec writes a process configuration for transfer over a private
// child stdin pipe. Callers must close the pipe immediately after encoding.
func EncodeProcessSpec(w io.Writer, cfg Config) error {
	if _, err := ProcessSpecForConfig(cfg).Config(); err != nil {
		return err
	}
	if err := json.NewEncoder(w).Encode(ProcessSpecForConfig(cfg)); err != nil {
		return fmt.Errorf("encode host process spec: %w", err)
	}
	return nil
}

// ProcessStatus is the control-plane view of a live or exited host.
type ProcessStatus struct {
	Protocol      int    `json:"protocol"`
	CheckoutReady bool   `json:"checkout_ready"`
	Record        Record `json:"record"`
}

// ProcessPreview contains saved terminal replay and the latest cell frame.
type ProcessPreview struct {
	Protocol int    `json:"protocol"`
	Replay   []byte `json:"replay,omitempty"`
	Frame    []byte `json:"frame,omitempty"`
}

// ControlRequest is a versioned command sent to a detached session host.
type ControlRequest struct {
	Protocol int    `json:"protocol"`
	Action   string `json:"action"`
	GraceMS  int    `json:"grace_ms,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	Rows     uint16 `json:"rows,omitempty"`
	Cols     uint16 `json:"cols,omitempty"`
	X        uint16 `json:"x,omitempty"`
	Y        uint16 `json:"y,omitempty"`
}

// ServeProcessAPI handles the private control endpoints for one session host.
// It returns false for paths not owned by the process API.
func (h *Host) ServeProcessAPI(w http.ResponseWriter, r *http.Request) bool {
	prefix := "/v1/sessions/" + h.cfg.SessionID + "/control/"
	if !bytes.HasPrefix([]byte(r.URL.Path), []byte(prefix)) {
		return false
	}
	path := r.URL.Path[len(prefix):]
	if r.Header.Get("X-Flows-Host-Nonce") != h.Record().StartNonce {
		http.Error(w, "invalid host nonce", http.StatusForbidden)
		return true
	}
	switch {
	case path == "state" && r.Method == http.MethodGet:
		ready := false
		select {
		case <-h.checkoutReady:
			ready = true
		default:
		}
		writeProcessJSON(w, ProcessStatus{Protocol: ProcessProtocolVersion, CheckoutReady: ready, Record: h.Record()})
	case path == "preview" && r.Method == http.MethodGet:
		writeProcessJSON(w, ProcessPreview{Protocol: ProcessProtocolVersion, Replay: h.Preview(), Frame: h.PreviewFrame()})
	case path == "command" && r.Method == http.MethodPost:
		h.handleProcessCommand(w, r)
	default:
		if path == "state" || path == "preview" || path == "command" {
			w.Header().Set("Allow", processAllowedMethod(path))
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		http.NotFound(w, r)
	}
	return true
}

func processAllowedMethod(path string) string {
	if path == "command" {
		return http.MethodPost
	}
	return http.MethodGet
}

func (h *Host) handleProcessCommand(w http.ResponseWriter, r *http.Request) {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	var req ControlRequest
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid host command", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		http.Error(w, "host command must contain one JSON value", http.StatusBadRequest)
		return
	}
	if req.Protocol != ProcessProtocolVersion {
		http.Error(w, "unsupported host process protocol", http.StatusBadRequest)
		return
	}
	var err error
	switch req.Action {
	case "interrupt":
		err = h.Interrupt()
	case "stop":
		grace := time.Duration(req.GraceMS) * time.Millisecond
		if req.GraceMS < 0 || req.GraceMS > 30_000 {
			http.Error(w, "invalid stop grace period", http.StatusBadRequest)
			return
		}
		err = h.RequestStop(grace)
	case "resize":
		err = h.Resize(req.Cols, req.Rows, req.X, req.Y)
	case "prompt":
		err = h.DeliverPrompt(req.Prompt)
	default:
		http.Error(w, "unknown host command", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeProcessJSON(w, ProcessStatus{Protocol: ProcessProtocolVersion, CheckoutReady: true, Record: h.Record()})
}

func writeProcessJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		return
	}
}

// ProcessAPIClient speaks to a detached host over its private Unix socket.
type ProcessAPIClient struct {
	http      *http.Client
	socket    string
	sessionID string
	nonce     string
}

// NewProcessAPIClient creates a control client for a previously recorded host.
func NewProcessAPIClient(socket, sessionID, nonce string) *ProcessAPIClient {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
	}}
	return &ProcessAPIClient{http: &http.Client{Transport: transport}, socket: socket, sessionID: sessionID, nonce: nonce}
}

// Close releases idle HTTP connections.
func (c *ProcessAPIClient) Close() { c.http.CloseIdleConnections() }

// State returns the host's current durable process status.
func (c *ProcessAPIClient) State(ctx context.Context) (ProcessStatus, error) {
	var status ProcessStatus
	err := c.request(ctx, http.MethodGet, "state", nil, &status)
	return status, err
}

// Preview returns the host's terminal replay and latest screen frame.
func (c *ProcessAPIClient) Preview(ctx context.Context) (ProcessPreview, error) {
	var preview ProcessPreview
	err := c.request(ctx, http.MethodGet, "preview", nil, &preview)
	return preview, err
}

// Command sends a control action to the host.
func (c *ProcessAPIClient) Command(ctx context.Context, command ControlRequest) (ProcessStatus, error) {
	command.Protocol = ProcessProtocolVersion
	var status ProcessStatus
	err := c.request(ctx, http.MethodPost, "command", command, &status)
	return status, err
}

func (c *ProcessAPIClient) request(ctx context.Context, method, action string, body any, out any) error {
	var requestBody io.Reader
	if body != nil {
		var encoded bytes.Buffer
		if err := json.NewEncoder(&encoded).Encode(body); err != nil {
			return err
		}
		requestBody = &encoded
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://flows.local/v1/sessions/"+c.sessionID+"/control/"+action, requestBody)
	if err != nil {
		return err
	}
	request.Header.Set("X-Flows-Host-Nonce", c.nonce)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("host control returned HTTP %d: %s", response.StatusCode, bytes.TrimSpace(message))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(out)
}
