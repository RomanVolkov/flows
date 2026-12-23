package localapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/paths"
)

func TestSessionManagerActivityLifecycle(t *testing.T) {
	sm := NewSessionManager(nil, t.TempDir())
	sm.mu.Lock()
	sm.adopted["sess-1"] = host.Record{SessionID: "sess-1", AttemptID: "att-1", Status: "running", Command: "/bin/claude"}
	sm.mu.Unlock()

	ch := sm.ActivityChanges()
	sm.InitActivity("att-1", "waiting")
	select {
	case <-ch:
	default:
		t.Fatal("InitActivity did not notify ActivityChanges")
	}

	got := sm.List()
	if len(got) != 1 || got[0].Activity != "waiting" || got[0].WaitingTurn != 0 {
		t.Fatalf("after blank InitActivity: %+v, want activity=waiting waiting_turn=0", got)
	}

	ch = sm.ActivityChanges()
	sm.UpdateActivity("att-1", "working", 100)
	select {
	case <-ch:
	default:
		t.Fatal("UpdateActivity(working) did not notify")
	}
	if got := sm.List()[0]; got.Activity != "working" || got.WaitingTurn != 0 {
		t.Fatalf("after working: %+v", got)
	}

	// Transition working -> waiting increments WaitingTurn.
	sm.UpdateActivity("att-1", "waiting", 200)
	if got := sm.List()[0]; got.Activity != "waiting" || got.WaitingTurn != 1 {
		t.Fatalf("after first waiting: %+v, want waiting_turn=1", got)
	}

	// Older signal is ignored.
	sm.UpdateActivity("att-1", "working", 150)
	if got := sm.List()[0]; got.Activity != "waiting" || got.WaitingTurn != 1 {
		t.Fatalf("stale signal overwrote state: %+v", got)
	}

	// Working -> waiting again increments WaitingTurn to 2.
	sm.UpdateActivity("att-1", "working", 300)
	sm.UpdateActivity("att-1", "waiting", 400)
	if got := sm.List()[0]; got.Activity != "waiting" || got.WaitingTurn != 2 {
		t.Fatalf("after second waiting: %+v, want waiting_turn=2", got)
	}

	// RecordExit clears activity.
	sm.RecordExit(host.Record{SessionID: "sess-1", AttemptID: "att-1", Status: "exited"})
	if got := sm.List()[0]; got.Activity != "" || got.WaitingTurn != 0 {
		t.Fatalf("after exit: %+v, want cleared activity", got)
	}
}

func TestAgentLaunchArgsHooksAndNotify(t *testing.T) {
	homeDir := t.TempDir()
	binDir := filepath.Join(homeDir, "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	fakeCLI := filepath.Join(binDir, "flows")
	if err := os.WriteFile(fakeCLI, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("HOME", homeDir)
	t.Setenv("FLOWS_HOME", filepath.Join(homeDir, "flows-home"))
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultSettings()
	settings.AutoRename = true
	if _, err := config.SaveSettings(home.Settings(), 0, settings); err != nil {
		t.Fatal(err)
	}
	m := &RunManager{home: home, sessions: NewSessionManager(nil, home.State)}

	// Claude gets a single --settings containing working/waiting hooks + naming-reply on Stop.
	claudeArgs := m.agentLaunchArgs(harness.KindClaude, "att-claude", true, []string{"--permission-mode", "bypassPermissions"})
	if len(claudeArgs) < 2 || claudeArgs[0] != "--settings" {
		t.Fatalf("expected --settings for claude, got %v", claudeArgs)
	}
	var claudeCfg struct {
		Hooks map[string][]struct {
			Matcher string              `json:"matcher"`
			Hooks   []map[string]string `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(claudeArgs[1]), &claudeCfg); err != nil {
		t.Fatalf("decode claude settings %q: %v", claudeArgs[1], err)
	}
	for _, ev := range []string{"UserPromptSubmit", "PreToolUse", "Notification", "Stop"} {
		if len(claudeCfg.Hooks[ev]) == 0 {
			t.Fatalf("claude settings missing hook %s: %+v", ev, claudeCfg.Hooks)
		}
	}
	if len(claudeCfg.Hooks["Stop"][0].Hooks) != 2 {
		t.Fatalf("expected Stop hook to combine agent-state + naming-reply, got %+v", claudeCfg.Hooks["Stop"])
	}

	// Codex gets -c notify=[..., "bridge", "codex-notify", actDir, namingDir].
	codexArgs := m.agentLaunchArgs(harness.KindCodex, "att-codex", true, []string{"-a", "never"})
	if len(codexArgs) < 2 || codexArgs[0] != "-c" || !strings.HasPrefix(codexArgs[1], "notify=") {
		t.Fatalf("expected -c notify=... for codex, got %v", codexArgs)
	}
	var notify []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(codexArgs[1], "notify=")), &notify); err != nil {
		t.Fatalf("decode codex notify: %v", err)
	}
	if len(notify) != 5 || notify[1] != "bridge" || notify[2] != "codex-notify" || notify[4] == "-" {
		t.Fatalf("unexpected codex notify args: %v", notify)
	}
}

func TestAgyTranscriptActivityAndPolling(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	writeLines := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// User input -> working.
	writeLines(`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`)
	if got, ok := agyTranscriptActivity(path); !ok || got != "working" {
		t.Fatalf("after USER_INPUT = (%q, %v), want (working, true)", got, ok)
	}

	// Planner running tool -> working.
	writeLines(
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"name":"run_command"}]}`,
	)
	if got, ok := agyTranscriptActivity(path); !ok || got != "working" {
		t.Fatalf("after tool_call = (%q, %v), want (working, true)", got, ok)
	}

	// Planner final response -> waiting.
	writeLines(
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","content":"done!","tool_calls":[]}`,
	)
	if got, ok := agyTranscriptActivity(path); !ok || got != "waiting" {
		t.Fatalf("after final reply = (%q, %v), want (waiting, true)", got, ok)
	}

	// Planner asking question -> waiting until answered.
	writeLines(
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"name":"ask_question","args":{"questions":"[]"}}]}`,
	)
	if got, ok := agyTranscriptActivity(path); !ok || got != "waiting" {
		t.Fatalf("after ask_question = (%q, %v), want (waiting, true)", got, ok)
	}

	// Poll combining state.json and last-input.json.
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("FLOWS_HOME", filepath.Join(homeDir, "flows-home"))
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(nil, home.State)
	sm.mu.Lock()
	sm.adopted["sess-poll"] = host.Record{SessionID: "sess-poll", AttemptID: "att-poll", Status: "running", Command: "/bin/codex"}
	sm.mu.Unlock()
	m := &RunManager{home: home, sessions: sm}
	sm.InitActivity("att-poll", "working")

	actDir := m.agentActivityDir("att-poll")
	if err := os.MkdirAll(actDir, 0700); err != nil {
		t.Fatal(err)
	}
	hostDir := filepath.Join(home.State, "hosts", "sess-poll")
	if err := os.MkdirAll(hostDir, 0700); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().UnixNano()
	_ = os.WriteFile(filepath.Join(actDir, "state.json"), mustJSON(t, map[string]any{"state": "waiting", "at": t1}), 0600)
	m.pollAgentActivity(map[string]agyActivityCacheEntry{})
	if got := sm.List()[0]; got.Activity != "waiting" || got.WaitingTurn != 1 {
		t.Fatalf("after state.json waiting: %+v", got)
	}

	// Newer Enter input switches back to working.
	t2 := t1 + 1000
	_ = os.WriteFile(filepath.Join(hostDir, "last-input.json"), mustJSON(t, map[string]any{"at": t2}), 0600)
	m.pollAgentActivity(map[string]agyActivityCacheEntry{})
	if got := sm.List()[0]; got.Activity != "working" || got.WaitingTurn != 1 {
		t.Fatalf("after last-input.json: %+v", got)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
