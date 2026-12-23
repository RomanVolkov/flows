package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRecordAgentStateCapturesClaudeSessionIDAndIgnoresSubagent(t *testing.T) {
	dir := t.TempDir()

	// Pipe parent hook JSON with session_id on stdin.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = origStdin })

	_, _ = w.WriteString(`{"hook_event_name":"UserPromptSubmit","session_id":"11111111-2222-4333-8444-555555555555"}`)
	_ = w.Close()
	recordAgentState(dir, "working")
	_ = r.Close()

	got, err := os.ReadFile(filepath.Join(dir, "conversation.id"))
	if err != nil {
		t.Fatalf("read conversation.id: %v", err)
	}
	if string(got) != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("conversation.id = %q", string(got))
	}

	// Subagent Stop hook must not overwrite state.json or conversation.id.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r2
	_, _ = w2.WriteString(`{"hook_event_name":"Stop","agent_id":"sub-1","session_id":"sub-session-id"}`)
	_ = w2.Close()
	recordAgentState(dir, "waiting")
	_ = r2.Close()

	gotAfter, err := os.ReadFile(filepath.Join(dir, "conversation.id"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAfter) != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("subagent overwrote conversation.id: %q", string(gotAfter))
	}
}

func TestRecordCodexNotifyCapturesThreadID(t *testing.T) {
	dir := t.TempDir()
	payload := `{"type":"agent-turn-complete","thread-id":"019c9999-aaaa-7bbb-8ccc-dddddddddddd","turn-id":"t1"}`
	recordCodexNotify(dir, "-", []string{payload})

	got, err := os.ReadFile(filepath.Join(dir, "conversation.id"))
	if err != nil {
		t.Fatalf("read conversation.id: %v", err)
	}
	if string(got) != "019c9999-aaaa-7bbb-8ccc-dddddddddddd" {
		t.Fatalf("conversation.id = %q", string(got))
	}
}
