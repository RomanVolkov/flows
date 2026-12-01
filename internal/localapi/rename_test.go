package localapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/store"
)

func TestRenameArgsUseReadOnlyNonInteractiveHarnessModes(t *testing.T) {
	for _, test := range []struct {
		kind harness.Kind
		want []string
	}{
		{harness.KindClaude, []string{"--print", "--output-format", "text", "--no-session-persistence", "--permission-mode", "plan"}},
		{harness.KindCodex, []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only"}},
		{harness.KindAgy, []string{"--print=prompt", "--output-format", "text", "--mode", "plan", "--disable-slash-commands"}},
	} {
		args, err := renameArgs(test.kind, "model-x", "prompt")
		if err != nil {
			t.Fatal(err)
		}
		for i, value := range test.want {
			if args[i] != value {
				t.Fatalf("%s args = %v, want prefix %v", test.kind, args, test.want)
			}
		}
		if test.kind == harness.KindCodex {
			if args[len(args)-3] != "--model" || args[len(args)-2] != "model-x" || args[len(args)-1] != "-" {
				t.Fatalf("%s model args = %v", test.kind, args)
			}
		} else if test.kind == harness.KindAgy {
			if args[len(args)-2] != "--model" || args[len(args)-1] != "model-x" || args[0] != "--print=prompt" {
				t.Fatalf("%s model/prompt args = %v", test.kind, args)
			}
		} else if args[len(args)-3] != "--model" || args[len(args)-2] != "model-x" || args[len(args)-1] != "prompt" {
			t.Fatalf("%s model/prompt args = %v", test.kind, args)
		}
	}
}

func TestTitleFromOutput(t *testing.T) {
	for input, want := range map[string]string{
		"  Fix OAuth callback handling\n":              "Fix OAuth callback handling",
		"```text\nGroup related workflow retries\n```": "Group related workflow retries",
		`{"title":"Repair flaky payment tests"}`:       "Repair flaky payment tests",
	} {
		got, err := titleFromOutput(input)
		if err != nil || got != want {
			t.Errorf("titleFromOutput(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := titleFromOutput("  \n  "); err == nil || !strings.Contains(err.Error(), "empty title") {
		t.Fatalf("empty response error = %v", err)
	}
}

func TestAutoRenameNodeRunsItsHarnessAndPersistsTheTitle(t *testing.T) {
	root := t.TempDir()
	home := paths.Home{State: root}
	state, err := store.Open(t.Context(), filepath.Join(root, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	runID, err := state.CreateRun(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	node, err := state.AddNode(t.Context(), store.NewNode{RunID: runID, Kind: "session", Name: "old title"})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := state.StartAttempt(t.Context(), node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "hosts", "session-1"), 0700); err != nil {
		t.Fatal(err)
	}
	frame := `{"cols":1,"rows":1,"lines":[{"y":0,"cells":[{"t":"Fix payment retry tests"}]}]}`
	if err := os.WriteFile(filepath.Join(root, "hosts", "session-1", "screen.json"), []byte(frame), 0600); err != nil {
		t.Fatal(err)
	}
	harnessPath := filepath.Join(root, "harness.sh")
	stdinPath := filepath.Join(root, "rename-prompt.txt")
	script := "#!/bin/sh\ncat > " + stdinPath + "\nprintf 'Improve payment retry tests\\n'\n"
	if err := os.WriteFile(harnessPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	runs := NewRunManager(home, state, nil)
	if err := os.MkdirAll(runs.intentsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	intent := LaunchIntent{
		RequestID: "rename-request", RunID: runID, NodeID: node.ID, AttemptID: attempt.ID,
		SessionID: "session-1", Harness: harness.KindCodex, WorkDir: root, Command: harnessPath,
	}
	if err := runs.saveIntent(intent); err != nil {
		t.Fatal(err)
	}
	renamed, err := runs.AutoRenameNode(context.Background(), node.ID)
	if err != nil || renamed.Name != "Improve payment retry tests" {
		t.Fatalf("auto-rename = %+v, err = %v", renamed, err)
	}
	stdin, err := os.ReadFile(stdinPath)
	if err != nil || !strings.Contains(string(stdin), "Recent terminal output:\nFix payment retry tests") {
		t.Fatalf("Codex rename stdin = %q, err = %v", stdin, err)
	}
	stored, err := state.Node(t.Context(), node.ID)
	if err != nil || stored.Name != renamed.Name {
		t.Fatalf("stored node = %+v, err = %v", stored, err)
	}
}
