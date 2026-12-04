package localapi

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/romanvolkov/flows/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
)

func (m *RunManager) namingDir() string { return filepath.Join(m.home.State, "pending-names") }

func (m *RunManager) namingLaunch(intent LaunchIntent, args []string) []string {
	settings, err := config.LoadSettings(m.home.Settings())
	if err != nil || !settings.AutoRename {
		return args
	}
	dir := filepath.Join(m.namingDir(), intent.AttemptID)
	cli, err := exec.LookPath(workflowCLIPath())
	if err != nil {
		return args
	}
	if os.MkdirAll(dir, 0700) != nil {
		return args
	}
	callback := []string{cli, "bridge", "naming-reply", dir}
	switch intent.Harness {
	case harness.KindCodex:
		raw, _ := json.Marshal(callback)
		return append([]string{"-c", "notify=" + string(raw)}, args...)
	case harness.KindClaude:
		for i, s := range callback {
			callback[i] = "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
		}
		hook := map[string]string{"type": "command", "command": strings.Join(callback, " ")}
		raw, _ := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": []any{hook}}}}})
		return append([]string{"--settings", string(raw)}, args...)
	}
	return args
}

type namingReply struct {
	at   time.Time
	text string
}

func (m *RunManager) namingReplies(intent LaunchIntent, dir string) []namingReply {
	var replies []namingReply
	if intent.Harness != harness.KindAgy {
		files, _ := filepath.Glob(filepath.Join(dir, "*.reply"))
		for _, file := range files {
			info, err := os.Stat(file)
			if err != nil {
				continue
			}
			data, err := os.ReadFile(file)
			if err == nil {
				replies = append(replies, namingReply{info.ModTime(), string(data)})
			}
		}
	} else {
		markers, _ := os.ReadDir(agyUsageDir(m.home, intent.AttemptID))
		for _, marker := range markers {
			logs := filepath.Join(m.home.Environment()["HOME"], ".gemini", "antigravity-cli", "brain", marker.Name(), ".system_generated", "logs")
			files, _ := filepath.Glob(filepath.Join(logs, "chunks", "transcript", "*.jsonl"))
			replies = append(replies, agyNamingReplies(append(files, filepath.Join(logs, "transcript.jsonl")))...)
		}
	}
	sort.Slice(replies, func(i, j int) bool { return replies[i].at.Before(replies[j].at) })
	return replies
}

// A planner may emit many tool calls within one user turn. Pair each input
// with its completed textual response across overlapping transcript chunks.
func agyNamingReplies(files []string) []namingReply {
	type row struct {
		Index                 int `json:"step_index"`
		Type, Status, Content string
		At                    time.Time         `json:"created_at"`
		Tools                 []json.RawMessage `json:"tool_calls"`
	}
	steps := map[int]row{}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 4096), 16<<20)
		for sc.Scan() {
			var r row
			if json.Unmarshal(sc.Bytes(), &r) == nil && r.Status == "DONE" && r.Content != "" && len(r.Tools) == 0 && (r.Type == "USER_INPUT" || r.Type == "PLANNER_RESPONSE") {
				r.Content = shortOutput(r.Content, 2000)
				steps[r.Index] = r
			}
		}
		f.Close()
	}
	indices := make([]int, 0, len(steps))
	for i := range steps {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	var replies []namingReply
	prompt := ""
	for _, i := range indices {
		r := steps[i]
		if r.Type == "USER_INPUT" {
			prompt = r.Content
		} else if prompt != "" {
			replies = append(replies, namingReply{r.At, prompt + "\n" + r.Content})
			prompt = ""
		}
	}
	return replies
}

func (m *RunManager) watchSessionNames(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	retry := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		entries, _ := os.ReadDir(m.namingDir())
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			dir := filepath.Join(m.namingDir(), entry.Name())
			if !entry.IsDir() || time.Now().Before(retry[dir]) {
				continue
			}
			intent, err := m.loadIntent(m.intentByAttemptPath(entry.Name()))
			if err != nil {
				continue
			}
			node, err := m.store.Node(ctx, intent.NodeID)
			if errors.Is(err, sql.ErrNoRows) {
				os.RemoveAll(dir)
				delete(retry, dir)
				continue
			}
			if err != nil {
				continue
			}
			settings, settingsErr := config.LoadSettings(m.home.Settings())
			if settingsErr != nil {
				continue
			}
			if !intent.ManualHarness || !settings.AutoRename || node.Name != string(intent.Harness) || node.AttemptID == nil || *node.AttemptID != intent.AttemptID {
				os.RemoveAll(dir)
				delete(retry, dir)
				continue
			}
			replies := m.namingReplies(intent, dir)
			if len(replies) == 0 && (node.Status == store.Succeeded || node.Status == store.Failed || node.Status == store.Cancelled || node.Status == store.Interrupted) {
				os.RemoveAll(dir)
				delete(retry, dir)
				continue
			}
			if len(replies) == 0 || len(replies) == 1 && time.Since(replies[0].at) < 15*time.Minute {
				continue
			}
			var parts []string
			for _, r := range replies[:min(2, len(replies))] {
				parts = append(parts, r.text)
			}
			title, err := generateTitle(ctx, intent, "Choose a descriptive title under 60 characters for this coding session. Return only the title. Do not use tools or modify files.\n\n"+strings.Join(parts, "\n\n"))
			if err == nil {
				settings, err = config.LoadSettings(m.home.Settings())
				if err == nil && settings.AutoRename {
					_, err = m.store.RenameDefaultSession(ctx, node.ID, title, string(intent.Harness), intent.AttemptID)
				}
			}
			if err != nil {
				retry[dir] = time.Now().Add(5 * time.Minute)
				continue
			}
			os.RemoveAll(dir)
			delete(retry, dir)
		}
	}
}
