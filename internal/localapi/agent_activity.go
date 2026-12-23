package localapi

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
)

func (m *RunManager) agentActivityRoot() string {
	return filepath.Join(m.home.State, "agent-activity")
}

func (m *RunManager) agentActivityDir(attemptID string) string {
	return filepath.Join(m.agentActivityRoot(), safeID(attemptID))
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// agentLaunchArgs configures per-session lifecycle hooks for live working vs
// waiting-for-input detection (merged cleanly with automatic naming hooks so
// Claude never receives duplicate --settings flags and Codex never receives
// conflicting notify overrides).
func (m *RunManager) agentLaunchArgs(kind harness.Kind, attemptID string, manualHarness bool, args []string) []string {
	cli, err := exec.LookPath(workflowCLIPath())
	if err != nil {
		return args
	}

	namingDir := ""
	if manualHarness {
		if settings, err := config.LoadSettings(m.home.Settings()); err == nil && settings.AutoRename {
			dir := filepath.Join(m.namingDir(), attemptID)
			if os.MkdirAll(dir, 0700) == nil {
				namingDir = dir
			}
		}
	}

	actDir := m.agentActivityDir(attemptID)
	if os.MkdirAll(actDir, 0700) != nil {
		actDir = ""
	}

	switch kind {
	case harness.KindCodex:
		if actDir == "" && namingDir == "" {
			return args
		}
		if actDir == "" {
			callback := []string{cli, "bridge", "naming-reply", namingDir}
			raw, _ := json.Marshal(callback)
			return append([]string{"-c", "notify=" + string(raw)}, args...)
		}
		nameArg := namingDir
		if nameArg == "" {
			nameArg = "-"
		}
		callback := []string{cli, "bridge", "codex-notify", actDir, nameArg}
		raw, _ := json.Marshal(callback)
		return append([]string{"-c", "notify=" + string(raw)}, args...)

	case harness.KindClaude:
		if actDir == "" && namingDir == "" {
			return args
		}
		hooks := map[string]any{}
		cmdHook := func(parts ...string) map[string]string {
			quoted := make([]string, len(parts))
			for i, p := range parts {
				quoted[i] = shellSingleQuote(p)
			}
			return map[string]string{"type": "command", "command": strings.Join(quoted, " ")}
		}
		var stopHooks []any
		if actDir != "" {
			working := cmdHook(cli, "bridge", "agent-state", actDir, "working")
			waiting := cmdHook(cli, "bridge", "agent-state", actDir, "waiting")
			hooks["UserPromptSubmit"] = []any{map[string]any{"hooks": []any{working}}}
			hooks["PreToolUse"] = []any{map[string]any{"hooks": []any{working}}}
			hooks["Notification"] = []any{map[string]any{
				"matcher": "permission_prompt|elicitation_dialog|idle_prompt",
				"hooks":   []any{waiting},
			}}
			stopHooks = append(stopHooks, waiting)
		}
		if namingDir != "" {
			stopHooks = append(stopHooks, cmdHook(cli, "bridge", "naming-reply", namingDir))
		}
		if len(stopHooks) > 0 {
			hooks["Stop"] = []any{map[string]any{"hooks": stopHooks}}
		}
		raw, _ := json.Marshal(map[string]any{"hooks": hooks})
		return append([]string{"--settings", string(raw)}, args...)
	}
	return args
}

type agentStateFile struct {
	State string `json:"state"`
	At    int64  `json:"at"`
}

func readAgentStateFile(path string) (agentStateFile, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return agentStateFile{}, false
	}
	var out agentStateFile
	if json.Unmarshal(raw, &out) != nil || (out.State != "working" && out.State != "waiting") {
		return agentStateFile{}, false
	}
	return out, true
}

func readLastInputAt(hostStateDir string) int64 {
	raw, err := os.ReadFile(filepath.Join(hostStateDir, "last-input.json"))
	if err != nil {
		return 0
	}
	var payload struct {
		At int64 `json:"at"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return 0
	}
	return payload.At
}

type agyActivityCacheEntry struct {
	size    int64
	modTime time.Time
	state   string
}

// agyTranscriptActivity inspects an Antigravity transcript.jsonl file to
// determine whether the agent is currently working or waiting for user input.
func agyTranscriptActivity(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	steps := map[int]agyTranscriptRow{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	for sc.Scan() {
		var r agyTranscriptRow
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		steps[r.Index] = r
	}
	if len(steps) == 0 {
		return "", false
	}
	indices := make([]int, 0, len(steps))
	for i := range steps {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	last := steps[indices[len(indices)-1]]

	if last.Status != "" && last.Status != "DONE" {
		return "working", true
	}
	if last.Type == "PLANNER_RESPONSE" {
		if len(last.Tools) == 0 {
			return "waiting", true
		}
		if ti, _, hasAsk := agyAskQuestion(last.Tools); hasAsk {
			if _, answered := findAgyAskAnswer(steps, last.Index, ti, len(last.Tools)); !answered {
				return "waiting", true
			}
		}
		return "working", true
	}
	return "working", true
}

func (m *RunManager) watchAgentActivity(ctx context.Context) {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	agyCache := map[string]agyActivityCacheEntry{}
	var lastCleanup time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		m.pollAgentActivity(agyCache)
		if time.Since(lastCleanup) >= 30*time.Second {
			m.cleanupAgentActivityDirs()
			lastCleanup = time.Now()
		}
	}
}

func (m *RunManager) pollAgentActivity(agyCache map[string]agyActivityCacheEntry) {
	live := m.sessions.List()
	homeDir := m.home.Environment()["HOME"]
	for _, s := range live {
		if s.Status != "running" {
			continue
		}
		hostDir := filepath.Join(m.home.State, "hosts", s.SessionID)
		inputAt := readLastInputAt(hostDir)
		cmdBase := filepath.Base(s.Command)

		if st, ok := readAgentStateFile(filepath.Join(m.agentActivityDir(s.AttemptID), "state.json")); ok {
			if inputAt > st.At {
				m.sessions.UpdateActivity(s.AttemptID, "working", inputAt)
			} else {
				m.sessions.UpdateActivity(s.AttemptID, st.State, st.At)
			}
			continue
		}

		if cmdBase == string(harness.KindAgy) || strings.Contains(strings.ToLower(cmdBase), "agy") {
			if state, at, ok := m.pollAgyActivity(s.AttemptID, homeDir, agyCache); ok {
				if inputAt > at {
					m.sessions.UpdateActivity(s.AttemptID, "working", inputAt)
				} else {
					m.sessions.UpdateActivity(s.AttemptID, state, at)
				}
				continue
			}
		}

		if inputAt > 0 {
			m.sessions.UpdateActivity(s.AttemptID, "working", inputAt)
		}
	}
}

func (m *RunManager) pollAgyActivity(attemptID, homeDir string, cache map[string]agyActivityCacheEntry) (string, int64, bool) {
	if homeDir == "" {
		return "", 0, false
	}
	markers, err := os.ReadDir(agyUsageDir(m.home, attemptID))
	if err != nil || len(markers) == 0 {
		return "", 0, false
	}
	var latestPath string
	var latestInfo os.FileInfo
	for _, marker := range markers {
		if !marker.Type().IsRegular() {
			continue
		}
		p := filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain", marker.Name(), ".system_generated", "logs", "transcript.jsonl")
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if latestInfo == nil || info.ModTime().After(latestInfo.ModTime()) {
			latestPath = p
			latestInfo = info
		}
	}
	if latestPath == "" || latestInfo == nil {
		return "", 0, false
	}
	if cached, ok := cache[latestPath]; ok && cached.size == latestInfo.Size() && cached.modTime.Equal(latestInfo.ModTime()) {
		return cached.state, latestInfo.ModTime().UnixNano(), cached.state != ""
	}
	state, ok := agyTranscriptActivity(latestPath)
	if !ok {
		return "", 0, false
	}
	cache[latestPath] = agyActivityCacheEntry{size: latestInfo.Size(), modTime: latestInfo.ModTime(), state: state}
	return state, latestInfo.ModTime().UnixNano(), true
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (m *RunManager) saveConversationID(attemptID, id string) {
	id = strings.TrimSpace(id)
	if attemptID == "" || id == "" {
		return
	}
	dir := m.agentActivityDir(attemptID)
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "conv-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	_, wErr := tmp.WriteString(id)
	cErr := tmp.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, filepath.Join(dir, "conversation.id"))
}

func (m *RunManager) loadConversationID(attemptID string) string {
	if attemptID == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(m.agentActivityDir(attemptID), "conversation.id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (m *RunManager) agyConversationID(attemptID string) string {
	if attemptID == "" {
		return ""
	}
	markers, err := os.ReadDir(agyUsageDir(m.home, attemptID))
	if err != nil || len(markers) == 0 {
		return ""
	}
	var bestName string
	var bestTime time.Time
	for _, marker := range markers {
		if !marker.Type().IsRegular() {
			continue
		}
		info, err := marker.Info()
		if err != nil {
			continue
		}
		if bestName == "" || info.ModTime().After(bestTime) {
			bestName = marker.Name()
			bestTime = info.ModTime()
		}
	}
	return strings.TrimSpace(bestName)
}

type workflowHarnessMeta struct {
	Harness        harness.Kind `json:"harness"`
	WorkDir        string       `json:"work_dir"`
	SessionID      string       `json:"session_id"`
	ConversationID string       `json:"conversation_id,omitempty"`
}

func (m *RunManager) saveWorkflowHarnessMeta(attemptID string, meta workflowHarnessMeta) {
	if attemptID == "" {
		return
	}
	dir := m.agentActivityDir(attemptID)
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "wf-meta-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	_, wErr := tmp.Write(raw)
	cErr := tmp.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, filepath.Join(dir, "workflow-harness.json"))
}

func (m *RunManager) loadWorkflowHarnessMeta(attemptID string) (workflowHarnessMeta, bool) {
	if attemptID == "" {
		return workflowHarnessMeta{}, false
	}
	raw, err := os.ReadFile(filepath.Join(m.agentActivityDir(attemptID), "workflow-harness.json"))
	if err != nil {
		return workflowHarnessMeta{}, false
	}
	var meta workflowHarnessMeta
	if json.Unmarshal(raw, &meta) != nil {
		return workflowHarnessMeta{}, false
	}
	return meta, true
}

func (m *RunManager) cleanupAgentActivityDirs() {
	entries, err := os.ReadDir(m.agentActivityRoot())
	if err != nil {
		return
	}
	active := make(map[string]bool)
	for _, s := range m.sessions.List() {
		if s.Status == "running" {
			active[safeID(s.AttemptID)] = true
		}
	}
	for _, e := range entries {
		if !e.IsDir() || active[e.Name()] {
			continue
		}
		dir := filepath.Join(m.agentActivityRoot(), e.Name())
		// Remove transient live-activity state, but keep conversation.id and
		// workflow-harness.json so interrupted sessions and workflows can resume.
		_ = os.Remove(filepath.Join(dir, "state.json"))
		if remaining, err := os.ReadDir(dir); err == nil && len(remaining) == 0 {
			_ = os.Remove(dir)
		}
	}
}
