package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestWorkspaceTrustPathsResolvesSymlinksAndGitRoot(t *testing.T) {
	if got := WorkspaceTrustPaths("  "); len(got) != 0 {
		t.Fatalf("empty workdir: got %v, want empty", got)
	}

	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(realRoot, "repo")
	sub := filepath.Join(repo, "nested", "pkg")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(realRoot, "repo-link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}

	got := WorkspaceTrustPaths(link)
	for _, want := range []string{link, sub, repo} {
		if !slices.Contains(got, want) {
			t.Fatalf("WorkspaceTrustPaths(%q) = %v, missing %q", link, got, want)
		}
	}

	// Git worktree uses a `.git` file rather than a directory.
	wt := filepath.Join(realRoot, "worktree")
	wtSub := filepath.Join(wt, "sub")
	if err := os.MkdirAll(wtSub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../repo/.git/worktrees/wt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wtPaths := WorkspaceTrustPaths(wtSub)
	if !slices.Contains(wtPaths, wt) || !slices.Contains(wtPaths, wtSub) {
		t.Fatalf("worktree paths = %v, want both %q and %q", wtPaths, wt, wtSub)
	}
}

func TestCodexTrustConfigArgsAndBuildLaunch(t *testing.T) {
	ctx := context.Background()
	binDir := t.TempDir()
	workDir := filepath.Join(t.TempDir(), "my project")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}

	codexBin := writeFixtureCLI(t, binDir, "codex", "codex-cli 0.174.0", "resume --config --ask-for-approval --sandbox --no-daemon")
	adp, err := ForKind(KindCodex)
	if err != nil {
		t.Fatal(err)
	}
	caps, err := adp.Probe(ctx, codexBin)
	if err != nil {
		t.Fatal(err)
	}
	if !caps.SupportsConfig {
		t.Fatalf("expected SupportsConfig=true, caps=%+v", caps)
	}

	wantOverride := "projects." + strconv.Quote(realWorkDir) + `.trust_level="trusted"`
	for _, resume := range []bool{false, true} {
		launch, err := adp.BuildLaunch(caps, LaunchSpec{
			Harness:        KindCodex,
			WorkDir:        workDir,
			Resume:         resume,
			ConversationID: "conv-1234",
			Profile:        Profile{Harness: KindCodex, CodexApprovalPolicy: "never", CodexSandboxMode: "danger-full-access"},
		})
		if err != nil {
			t.Fatalf("BuildLaunch(resume=%v): %v", resume, err)
		}
		found := false
		for i := 0; i+1 < len(launch.Argv); i++ {
			if launch.Argv[i] == "-c" && launch.Argv[i+1] == wantOverride {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("resume=%v: argv %v missing -c %s", resume, launch.Argv, wantOverride)
		}
		if resume {
			cfgIdx := slices.Index(launch.Argv, "-c")
			resIdx := slices.Index(launch.Argv, "resume")
			if cfgIdx < 0 || resIdx < 0 || cfgIdx > resIdx {
				t.Fatalf("resume argv should place -c before resume: %v", launch.Argv)
			}
		}
	}
}

func TestEnsureClaudeWorkspaceTrusted(t *testing.T) {
	home := t.TempDir()
	workDir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(home, ".claude.json")
	initial := map[string]any{
		"userID": "keep-me",
		"projects": map[string]any{
			realWorkDir: map[string]any{
				"allowedTools": []string{"Read"},
			},
			"/other/repo": map[string]any{
				"hasTrustDialogAccepted": false,
			},
		},
	}
	raw, _ := json.MarshalIndent(initial, "", "  ")
	if err := os.WriteFile(configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	if err := EnsureClaudeWorkspaceTrusted(workDir, home, nil); err != nil {
		t.Fatalf("EnsureClaudeWorkspaceTrusted: %v", err)
	}

	updatedRaw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var updated map[string]any
	if err := json.Unmarshal(updatedRaw, &updated); err != nil {
		t.Fatal(err)
	}
	if updated["userID"] != "keep-me" {
		t.Fatalf("lost top-level key userID: %v", updated)
	}
	projects := updated["projects"].(map[string]any)
	entry := projects[realWorkDir].(map[string]any)
	if entry["hasTrustDialogAccepted"] != true {
		t.Fatalf("expected hasTrustDialogAccepted=true for %q, got %v", realWorkDir, entry)
	}
	if _, ok := entry["allowedTools"]; !ok {
		t.Fatalf("lost existing project key allowedTools: %v", entry)
	}
	other := projects["/other/repo"].(map[string]any)
	if other["hasTrustDialogAccepted"] != false {
		t.Fatalf("mutated unrelated project entry: %v", other)
	}

	// Second call is a no-op (file mtime/content unchanged).
	infoBefore, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureClaudeWorkspaceTrusted(workDir, home, nil); err != nil {
		t.Fatalf("second EnsureClaudeWorkspaceTrusted: %v", err)
	}
	infoAfter, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("expected no-op rewrite when already trusted")
	}

	// CLAUDE_CONFIG_DIR overrides homeDir.
	customDir := filepath.Join(t.TempDir(), "claude-cfg")
	if err := EnsureClaudeWorkspaceTrusted(workDir, home, []string{"CLAUDE_CONFIG_DIR=" + customDir}); err != nil {
		t.Fatalf("CLAUDE_CONFIG_DIR trust: %v", err)
	}
	if _, err := os.Stat(filepath.Join(customDir, ".claude.json")); err != nil {
		t.Fatalf("expected .claude.json under CLAUDE_CONFIG_DIR: %v", err)
	}

	// Corrupt JSON must fail without destroying the file.
	corruptHome := t.TempDir()
	corruptPath := filepath.Join(corruptHome, ".claude.json")
	if err := os.WriteFile(corruptPath, []byte("{not valid json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureClaudeWorkspaceTrusted(workDir, corruptHome, nil); err == nil {
		t.Fatal("expected error for corrupt .claude.json")
	}
	afterCorrupt, _ := os.ReadFile(corruptPath)
	if string(afterCorrupt) != "{not valid json" {
		t.Fatalf("corrupt file was modified: %q", string(afterCorrupt))
	}

	// Concurrent updates across distinct workspaces preserve all entries.
	concHome := t.TempDir()
	var wg sync.WaitGroup
	dirs := make([]string, 8)
	for i := range dirs {
		d := filepath.Join(t.TempDir(), "ws-"+strconv.Itoa(i))
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		realD, _ := filepath.EvalSymlinks(d)
		dirs[i] = realD
		wg.Add(1)
		go func(dir string) {
			defer wg.Done()
			if err := EnsureClaudeWorkspaceTrusted(dir, concHome, nil); err != nil {
				t.Errorf("concurrent trust %q: %v", dir, err)
			}
		}(d)
	}
	wg.Wait()
	concRaw, err := os.ReadFile(filepath.Join(concHome, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var concRoot map[string]any
	if err := json.Unmarshal(concRaw, &concRoot); err != nil {
		t.Fatal(err)
	}
	concProjects := concRoot["projects"].(map[string]any)
	for _, d := range dirs {
		e, ok := concProjects[d].(map[string]any)
		if !ok || e["hasTrustDialogAccepted"] != true {
			t.Fatalf("missing concurrent trust entry for %q in %v", d, concProjects)
		}
	}
}

func TestAgyTrustedWorkspacesMergesWithoutMutatingSettings(t *testing.T) {
	home := t.TempDir()
	settingsPath := filepath.Join(home, "settings.json")
	orig := `{"trustedWorkspaces":["/existing/one","/existing/two"],"model":"test"}`
	if err := os.WriteFile(settingsPath, []byte(orig), 0600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "agy-ws")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	realWorkDir, _ := filepath.EvalSymlinks(workDir)

	got := AgyTrustedWorkspaces(settingsPath, workDir)
	for _, want := range []string{"/existing/one", "/existing/two", realWorkDir} {
		if !slices.Contains(got, want) {
			t.Fatalf("AgyTrustedWorkspaces = %v, missing %q", got, want)
		}
	}
	after, _ := os.ReadFile(settingsPath)
	if strings.TrimSpace(string(after)) != orig {
		t.Fatalf("settings.json should not be mutated")
	}
}
