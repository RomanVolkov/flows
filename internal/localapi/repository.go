package localapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var scpGitRemote = regexp.MustCompile(`^[^/@\s]+@[^:/\s]+:.+`)

func isGitRemote(value string) bool {
	if scpGitRemote.MatchString(value) {
		return true
	}
	u, err := url.Parse(value)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "https", "http", "ssh", "git":
		return u.Host != ""
	case "file":
		return u.Path != ""
	default:
		return false
	}
}

func cloneRepository(ctx context.Context, stateDir, remote string) (string, error) {
	if !isGitRemote(remote) {
		return "", errors.New("repository must be a Git URL")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return "", errors.New("git is required to clone a repository")
	}
	root := filepath.Join(stateDir, "chats")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", fmt.Errorf("create Flows chat directory: %w", err)
	}
	destination, err := os.MkdirTemp(root, "session-repo-")
	if err != nil {
		return "", fmt.Errorf("create repository directory: %w", err)
	}
	cmd := exec.CommandContext(ctx, git, "clone", "--", remote, destination)
	output, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(destination)
		message := strings.TrimSpace(string(output))
		if message != "" {
			if len(message) > 500 {
				message = message[:500]
			}
			return "", fmt.Errorf("clone repository: %s", message)
		}
		return "", fmt.Errorf("clone repository: %w", err)
	}
	return destination, nil
}
