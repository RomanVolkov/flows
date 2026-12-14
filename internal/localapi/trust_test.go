package localapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/romanvolkov/flows/internal/paths"
)

func TestAgyUsageLaunchIncludesTrustedWorkspaces(t *testing.T) {
	userHome := t.TempDir()
	flowsHome := filepath.Join(userHome, "flows")
	t.Setenv("HOME", userHome)
	t.Setenv("FLOWS_HOME", flowsHome)
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	agyDir := filepath.Join(userHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(agyDir, "settings.json")
	orig := `{"trustedWorkspaces":["/already/trusted"]}`
	if err := os.WriteFile(settingsPath, []byte(orig), 0600); err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}

	m := &RunManager{home: home}
	args, _ := m.agyUsageLaunch("att-1", workDir, []string{"--dangerously-skip-permissions"}, nil)
	if len(args) < 2 || args[0] != "--settings" {
		t.Fatalf("expected --settings override first, got %v", args)
	}
	var override struct {
		TrustedWorkspaces []string `json:"trustedWorkspaces"`
	}
	if err := json.Unmarshal([]byte(args[1]), &override); err != nil {
		t.Fatalf("decode --settings JSON %q: %v", args[1], err)
	}
	if !slices.Contains(override.TrustedWorkspaces, "/already/trusted") || !slices.Contains(override.TrustedWorkspaces, realWorkDir) {
		t.Fatalf("trustedWorkspaces = %v, want /already/trusted and %q", override.TrustedWorkspaces, realWorkDir)
	}
	after, _ := os.ReadFile(settingsPath)
	if string(after) != orig {
		t.Fatalf("expected user settings.json to remain unchanged")
	}
}
