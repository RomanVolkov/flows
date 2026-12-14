package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var claudeTrustMu sync.Mutex

// WorkspaceTrustPaths returns the deduplicated absolute paths a harness may
// check when evaluating workspace trust for workDir: the cleaned absolute path,
// its symlink-resolved real path (when different), and any enclosing git
// repository root(s).
func WorkspaceTrustPaths(workDir string) []string {
	if strings.TrimSpace(workDir) == "" {
		return nil
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return nil
	}
	abs = filepath.Clean(abs)

	var paths []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || slices.Contains(paths, p) {
			return
		}
		paths = append(paths, p)
	}

	add(abs)
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		add(realPath)
	}
	// Walk upward from each known path so subdirectories of a git repo/worktree
	// also trust the repository root that Claude/Codex evaluate.
	for _, base := range append([]string(nil), paths...) {
		if root := findGitRoot(base); root != "" {
			add(root)
			if realRoot, err := filepath.EvalSymlinks(root); err == nil {
				add(realRoot)
			}
		}
	}
	return paths
}

func findGitRoot(dir string) string {
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// CodexTrustConfigArgs returns per-session Codex CLI `-c` overrides marking
// workDir (and its resolved/git-root paths) as trusted without mutating the
// user's ~/.codex/config.toml.
func CodexTrustConfigArgs(workDir string) []string {
	paths := WorkspaceTrustPaths(workDir)
	if len(paths) == 0 {
		return nil
	}
	args := make([]string, 0, len(paths)*2)
	for _, p := range paths {
		args = append(args, "-c", fmt.Sprintf("projects.%s.trust_level=\"trusted\"", strconv.Quote(p)))
	}
	return args
}

// AgyTrustedWorkspaces reads existing trustedWorkspaces from an Antigravity
// settings.json (if present) and returns a deduplicated slice that also
// includes workDir's trust paths for a per-session `--settings` override.
func AgyTrustedWorkspaces(settingsPath, workDir string) []string {
	var existing []string
	if settingsPath != "" {
		var settings struct {
			TrustedWorkspaces []string `json:"trustedWorkspaces"`
		}
		if raw, err := os.ReadFile(settingsPath); err == nil {
			_ = json.Unmarshal(raw, &settings)
			existing = settings.TrustedWorkspaces
		}
	}
	out := make([]string, 0, len(existing)+2)
	for _, p := range existing {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range WorkspaceTrustPaths(workDir) {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// EnsureClaudeWorkspaceTrusted marks workDir (and its symlink-resolved / git
// root paths) as trusted in Claude Code's config file (~/.claude.json or
// $CLAUDE_CONFIG_DIR/.claude.json) so interactive PTY sessions launched by
// Flows do not block on the workspace trust dialog. Existing keys are
// preserved and the write is lock-protected and atomic.
func EnsureClaudeWorkspaceTrusted(workDir, homeDir string, env []string) error {
	paths := WorkspaceTrustPaths(workDir)
	if len(paths) == 0 {
		return nil
	}
	configPath, err := claudeConfigPath(homeDir, env)
	if err != nil {
		return err
	}

	claudeTrustMu.Lock()
	defer claudeTrustMu.Unlock()

	unlock, err := lockClaudeConfig(configPath)
	if err != nil {
		return err
	}
	defer unlock()

	mode := os.FileMode(0600)
	root := map[string]any{}
	if info, err := os.Stat(configPath); err == nil {
		mode = info.Mode().Perm()
		raw, err := os.ReadFile(configPath)
		if err != nil {
			return fmt.Errorf("read claude config: %w", err)
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &root); err != nil {
				return fmt.Errorf("parse claude config: %w", err)
			}
			if root == nil {
				root = map[string]any{}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat claude config: %w", err)
	}

	projects, ok := root["projects"].(map[string]any)
	if !ok || projects == nil {
		projects = map[string]any{}
		root["projects"] = projects
	}

	changed := false
	for _, p := range paths {
		entry, ok := projects[p].(map[string]any)
		if !ok || entry == nil {
			entry = map[string]any{}
			projects[p] = entry
		}
		if accepted, ok := entry["hasTrustDialogAccepted"].(bool); !ok || !accepted {
			entry["hasTrustDialogAccepted"] = true
			changed = true
		}
	}
	if !changed {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		return fmt.Errorf("prepare claude config dir: %w", err)
	}
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("encode claude config: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".claude.json.flows-*")
	if err != nil {
		return fmt.Errorf("create temp claude config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp claude config: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp claude config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp claude config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp claude config: %w", err)
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		return fmt.Errorf("replace claude config: %w", err)
	}
	cleanup = false
	return nil
}

func claudeConfigPath(homeDir string, env []string) (string, error) {
	if dir := lookupEnvSlice(env, "CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, ".claude.json"), nil
	}
	if homeDir != "" {
		return filepath.Join(homeDir, ".claude.json"), nil
	}
	if home := lookupEnvSlice(env, "HOME"); home != "" {
		return filepath.Join(home, ".claude.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home for claude config: %w", err)
	}
	return filepath.Join(home, ".claude.json"), nil
}

func lookupEnvSlice(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, prefix); ok {
			val = after
		}
	}
	return val
}

func lockClaudeConfig(configPath string) (func(), error) {
	sum := sha256.Sum256([]byte(filepath.Clean(configPath)))
	lockPath := filepath.Join(os.TempDir(), "flows-claude-trust-"+hex.EncodeToString(sum[:8])+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open claude trust lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock claude trust file: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
