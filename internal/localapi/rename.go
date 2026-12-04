package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/store"
)

const renameTimeout = 45 * time.Second

func (m *RunManager) AutoRenameNode(ctx context.Context, nodeID string) (store.Node, error) {
	node, err := m.store.Node(ctx, nodeID)
	if err != nil {
		return store.Node{}, err
	}
	if node.Kind != "session" || node.AttemptID == nil {
		return store.Node{}, errors.New("only session nodes with a harness attempt can be renamed automatically")
	}
	intent, err := m.loadIntent(m.intentByAttemptPath(*node.AttemptID))
	if err != nil {
		return store.Node{}, fmt.Errorf("load session harness: %w", err)
	}
	frame, err := m.sessionFrame(*node.AttemptID, intent)
	if err != nil {
		return store.Node{}, err
	}
	prompt := "Choose a concise, descriptive title for this coding session based on its recent terminal output. Return only the title, on one line, with no quotes or explanation. Keep it under 60 characters. Do not use tools or modify files.\n\nRecent terminal output:\n" + frame
	name, err := generateTitle(ctx, intent, prompt)
	if err != nil {
		return store.Node{}, err
	}
	return m.store.RenameNode(ctx, nodeID, name)
}

func generateTitle(ctx context.Context, intent LaunchIntent, prompt string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, renameTimeout)
	defer cancel()
	args, err := renameArgs(intent.Harness, intent.Profile.Model, prompt)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(callCtx, intent.Command, args...)
	cmd.Dir = intent.WorkDir
	if intent.Harness == harness.KindCodex {
		cmd.Stdin = strings.NewReader(prompt)
	}
	output, err := cmd.Output()
	if err != nil {
		if callCtx.Err() != nil {
			return "", fmt.Errorf("title generation timed out after %s", renameTimeout)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			message := strings.TrimSpace(string(exitErr.Stderr))
			if message != "" {
				return "", fmt.Errorf("%s title generation failed: %s", intent.Harness, shortOutput(message, 300))
			}
		}
		return "", fmt.Errorf("%s title generation failed: %w", intent.Harness, err)
	}
	name, err := titleFromOutput(string(output))
	if err != nil {
		return "", err
	}
	return name, nil
}

func handleNodeAutoRename(w http.ResponseWriter, r *http.Request, runs *RunManager, nodeID string) {
	if !method(w, r, http.MethodPost) {
		return
	}
	if runs == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "run manager not configured")
		return
	}
	node, err := runs.AutoRenameNode(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "rename_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, node)
}

func renameArgs(kind harness.Kind, model, prompt string) ([]string, error) {
	var args []string
	switch kind {
	case harness.KindClaude:
		args = []string{"--print", "--output-format", "text", "--no-session-persistence", "--permission-mode", "plan"}
	case harness.KindCodex:
		args = []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only"}
	case harness.KindAgy:
		args = []string{"--print=" + prompt, "--output-format", "text", "--mode", "plan", "--disable-slash-commands"}
	default:
		return nil, fmt.Errorf("unsupported harness for title generation: %q", kind)
	}
	if model != "" {
		if kind == harness.KindCodex {
			args = append(args, "--model", model)
		} else {
			args = append(args, "--model", model)
		}
	}
	if kind == harness.KindCodex {
		return append(args, "-"), nil
	}
	if kind == harness.KindAgy {
		return args, nil
	}
	return append(args, prompt), nil
}

func (m *RunManager) sessionFrame(attempt string, intent LaunchIntent) (string, error) {
	m.mu.Lock()
	h := m.hosts[attempt]
	m.mu.Unlock()
	var data []byte
	var record host.Record
	if h != nil {
		data = h.PreviewFrame()
		if len(data) == 0 {
			replay := h.Preview()
			record = h.Record()
			data, _ = host.RenderReplayFrame(replay, record.Cols, record.Rows)
		}
	} else {
		stateDir := filepath.Join(m.home.State, "hosts", intent.SessionID)
		data, _ = os.ReadFile(filepath.Join(stateDir, "screen.json"))
		if len(data) == 0 {
			replay, _ := os.ReadFile(filepath.Join(stateDir, "snapshot.bin"))
			record, _ = host.LoadRecord(stateDir)
			data, _ = host.RenderReplayFrame(replay, record.Cols, record.Rows)
		}
	}
	if len(data) == 0 {
		return "", errors.New("session has no terminal output to use for a title")
	}
	var frame struct {
		Cols  int `json:"cols"`
		Rows  int `json:"rows"`
		Lines []struct {
			Y     int `json:"y"`
			Cells []struct {
				Text string `json:"t"`
			} `json:"cells"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return "", fmt.Errorf("read session terminal output: %w", err)
	}
	rows := make([]string, max(0, frame.Rows))
	for _, line := range frame.Lines {
		if line.Y < 0 || line.Y >= len(rows) {
			continue
		}
		var b strings.Builder
		for _, cell := range line.Cells {
			b.WriteString(cell.Text)
		}
		rows[line.Y] = strings.TrimRight(b.String(), " \t")
	}
	text := strings.TrimSpace(strings.Join(rows, "\n"))
	if text == "" {
		return "", errors.New("session has no terminal output to use for a title")
	}
	return shortOutput(text, 12000), nil
}

func titleFromOutput(output string) (string, error) {
	output = strings.TrimSpace(output)
	if strings.HasPrefix(output, "```") {
		lines := strings.Split(output, "\n")
		if len(lines) > 1 {
			lines = lines[1:]
		}
		if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "```") {
			lines = lines[:len(lines)-1]
		}
		output = strings.TrimSpace(strings.Join(lines, "\n"))
	}
	if strings.HasPrefix(output, "{") {
		var value struct {
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(output), &value) == nil && value.Title != "" {
			output = value.Title
		}
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(strings.Trim(line, "\"'`*# "))
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > 80 {
			line = string([]rune(line)[:80])
		}
		return line, nil
	}
	return "", errors.New("harness returned an empty title")
}

func shortOutput(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}
