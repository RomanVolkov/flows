package localapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgyNamingRepliesCountsTwoAnsweredQuestions(t *testing.T) {
	path := writeTranscript(t,
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T15:00:00Z","content":"Plan terminal file drag and drop"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:05Z","tool_calls":[{"name":"read_file","args":{}}]}`,
		`{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-08T15:00:06Z","content":"file contents"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:10Z","content":"Found TerminalView.","tool_calls":[{"name":"ask_question","args":{"questions":"[{\"question\":\"Which scope should this plan cover?\"}]"}}]}`,
		`{"step_index":4,"type":"GENERIC","status":"DONE","created_at":"2026-12-08T15:00:30Z","content":"Created At: 2026-12-08T16:00:10+01:00\nCompleted At: 2026-12-08T16:00:30+01:00\nDuration: 20s\nA1: Native macOS TerminalView"}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:35Z","tool_calls":[{"name":"ask_question","args":{"questions":[{"question":"Which testing approach?"}]}},{"name":"run_command","args":{}}]}`,
		`{"step_index":6,"type":"GENERIC","status":"DONE","created_at":"2026-12-08T15:00:50Z","content":"Created At: 2026-12-08T16:00:35+01:00\nCompleted At: 2026-12-08T16:00:50+01:00\nDuration: 15s\nA1: Regular (code first, then tests)"}`,
		`{"step_index":7,"type":"GENERIC","status":"DONE","created_at":"2026-12-08T15:00:50Z","content":"Command exited with code 0."}`,
	)

	replies := agyNamingReplies([]string{path})
	if len(replies) != 2 {
		t.Fatalf("len(replies) = %d, want 2: %+v", len(replies), replies)
	}
	if !strings.Contains(replies[0].text, "Plan terminal file drag and drop") ||
		!strings.Contains(replies[0].text, "Which scope should this plan cover?") ||
		!strings.Contains(replies[0].text, "A1: Native macOS TerminalView") {
		t.Errorf("replies[0].text = %q", replies[0].text)
	}
	if strings.Contains(replies[0].text, "Created At:") {
		t.Errorf("replies[0].text should strip metadata headers: %q", replies[0].text)
	}
	if !strings.Contains(replies[1].text, "Which testing approach?") ||
		!strings.Contains(replies[1].text, "A1: Regular (code first, then tests)") {
		t.Errorf("replies[1].text = %q", replies[1].text)
	}
}

func TestAgyNamingRepliesIgnoresUnansweredQuestion(t *testing.T) {
	path := writeTranscript(t,
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T15:00:00Z","content":"Research drag and drop"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:05Z","tool_calls":[{"name":"ask_question","args":{"questions":"[{\"question\":\"Which scope?\"}]"}}]}`,
		`{"step_index":2,"type":"GENERIC","status":"RUNNING","created_at":"2026-12-08T15:00:06Z","content":""}`,
	)

	replies := agyNamingReplies([]string{path})
	if len(replies) != 0 {
		t.Fatalf("len(replies) = %d, want 0 for unanswered question: %+v", len(replies), replies)
	}
}

func TestAgyNamingRepliesPairsFinalResponseAfterSingleAnsweredQuestion(t *testing.T) {
	path := writeTranscript(t,
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T15:00:00Z","content":"Add drag and drop"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:05Z","tool_calls":[{"name":"ask_question","args":{"questions":"[{\"question\":\"Native only?\"}]"}}]}`,
		`{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-08T15:00:15Z","content":"Duration: 10s\nA1: Yes"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:30Z","content":"Implemented native TerminalView drag and drop."}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:35Z","content":"Extra stray status message"}`,
	)

	replies := agyNamingReplies([]string{path})
	if len(replies) != 2 {
		t.Fatalf("len(replies) = %d, want 2: %+v", len(replies), replies)
	}
	if replies[1].text != "Implemented native TerminalView drag and drop." {
		t.Errorf("replies[1].text = %q", replies[1].text)
	}
}

func TestAgyNamingRepliesPreservesPlainMultiTurnBehavior(t *testing.T) {
	path := writeTranscript(t,
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T15:00:00Z","content":"Question one"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:05Z","tool_calls":[{"name":"run_command","args":{}}]}`,
		`{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-08T15:00:06Z","content":"cmd output"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:00:10Z","content":"Answer one"}`,
		`{"step_index":4,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T15:01:00Z","content":"Question two"}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T15:01:10Z","content":"Answer two"}`,
	)

	replies := agyNamingReplies([]string{path})
	if len(replies) != 2 {
		t.Fatalf("len(replies) = %d, want 2: %+v", len(replies), replies)
	}
	if replies[0].text != "Question one\nAnswer one" || replies[1].text != "Question two\nAnswer two" {
		t.Errorf("unexpected replies: %+v", replies)
	}
}
