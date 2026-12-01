package localapi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestIsGitRemote(t *testing.T) {
	for _, value := range []string{
		"https://github.com/example/project.git",
		"ssh://git@github.com/example/project.git",
		"git@github.com:example/project.git",
		"file:///tmp/project.git",
	} {
		if !isGitRemote(value) {
			t.Errorf("isGitRemote(%q) = false", value)
		}
	}
	for _, value := range []string{"/Users/example/project", "~/project", "relative/project", "ftp://example.com/project"} {
		if isGitRemote(value) {
			t.Errorf("isGitRemote(%q) = true", value)
		}
	}
}

func TestCloneRepositoryFromLocalGitURL(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is unavailable")
	}
	source := t.TempDir()
	for _, args := range [][]string{{"init", "-q", source}, {"-C", source, "config", "user.name", "Flows Test"}, {"-C", source, "config", "user.email", "flows@example.test"}} {
		if output, err := exec.Command(git, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("repository fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-C", source, "add", "README.md"}, {"-C", source, "commit", "-qm", "fixture"}} {
		if output, err := exec.Command(git, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	destination, err := cloneRepository(context.Background(), t.TempDir(), "file://"+source)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "README.md"))
	if err != nil || string(data) != "repository fixture\n" {
		t.Fatalf("cloned README = %q, err = %v", data, err)
	}
}
