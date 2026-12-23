package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// recordNamingReply runs as a per-session completion callback. The daemon
// removes the directory once the title has been applied.
func recordNamingReply(dir string, args []string) {
	if !filepath.IsAbs(dir) {
		return
	}
	entries, err := filepath.Glob(filepath.Join(dir, "*.reply"))
	if err != nil || len(entries) >= 2 {
		return
	}
	var message, key string
	if len(args) == 1 {
		var event struct {
			Type   string
			TurnID string   `json:"turn-id"`
			Inputs []string `json:"input-messages"`
			Reply  string   `json:"last-assistant-message"`
		}
		if json.Unmarshal([]byte(args[0]), &event) != nil || event.Type != "agent-turn-complete" || event.Reply == "" {
			return
		}
		key = event.TurnID
		message = strings.Join(event.Inputs, "\n") + "\n" + event.Reply
	} else {
		var event struct {
			Event      string `json:"hook_event_name"`
			Agent      string `json:"agent_id"`
			Reply      string `json:"last_assistant_message"`
			Transcript string `json:"transcript_path"`
		}
		if json.NewDecoder(io.LimitReader(os.Stdin, 8<<20)).Decode(&event) != nil || event.Event != "Stop" || event.Agent != "" || event.Reply == "" {
			return
		}
		message = event.Reply
		if info, err := os.Stat(event.Transcript); err == nil {
			key = fmt.Sprint(info.Size())
		}
	}
	if key == "" {
		key = message
	}
	runes := []rune(message)
	if len(runes) > 4000 {
		runes = runes[:4000]
	}
	file, err := os.CreateTemp(dir, "reply-")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(string(runes))
	closeErr := file.Close()
	if err == nil && closeErr == nil {
		_ = os.Link(file.Name(), filepath.Join(dir, fmt.Sprintf("%x.reply", sha256.Sum256([]byte(key)))))
	}
}

// recordAgentState persists a live agent's working/waiting transition for
// flowsd to surface on the canvas and command palette, and records the
// provider conversation/session ID when supplied in the hook payload.
func recordAgentState(dir, state string) {
	if !filepath.IsAbs(dir) || (state != "working" && state != "waiting") {
		return
	}
	if info, err := os.Stdin.Stat(); err == nil && (info.Mode()&os.ModeCharDevice) == 0 {
		var hook struct {
			Event     string `json:"hook_event_name"`
			Agent     string `json:"agent_id"`
			SessionID string `json:"session_id"`
		}
		if json.NewDecoder(io.LimitReader(os.Stdin, 1<<20)).Decode(&hook) == nil {
			// Ignore subagent Stop hooks in Claude Code so a child agent finishing
			// does not prematurely mark the parent interactive session as waiting.
			if state == "waiting" && hook.Event == "Stop" && hook.Agent != "" {
				return
			}
			if hook.Agent == "" && strings.TrimSpace(hook.SessionID) != "" {
				writeConversationIDFile(dir, hook.SessionID)
			}
		}
	}
	writeAgentStateFile(dir, state)
}

// recordCodexNotify handles Codex's single notify callback, updating live
// activity state, recording the thread/session ID for resume, and (when
// configured) automatic session naming.
func recordCodexNotify(stateDir, namingDir string, payloadArgs []string) {
	if filepath.IsAbs(stateDir) {
		if len(payloadArgs) > 0 {
			var payload struct {
				ThreadID        string `json:"thread-id"`
				ThreadIDUnder   string `json:"thread_id"`
				SessionID       string `json:"session_id"`
				SessionIDHyphen string `json:"session-id"`
			}
			if json.Unmarshal([]byte(payloadArgs[0]), &payload) == nil {
				for _, candidate := range []string{payload.ThreadID, payload.ThreadIDUnder, payload.SessionID, payload.SessionIDHyphen} {
					if strings.TrimSpace(candidate) != "" {
						writeConversationIDFile(stateDir, candidate)
						break
					}
				}
			}
		}
		writeAgentStateFile(stateDir, "waiting")
	}
	if namingDir != "" && namingDir != "-" && len(payloadArgs) > 0 {
		recordNamingReply(namingDir, payloadArgs)
	}
}

func writeConversationIDFile(dir, id string) {
	id = strings.TrimSpace(id)
	if id == "" || os.MkdirAll(dir, 0700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "conv-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	_, wErr := tmp.WriteString(id)
	cErr := tmp.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, filepath.Join(dir, "conversation.id"))
}

func writeAgentStateFile(dir, state string) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	payload, err := json.Marshal(struct {
		State string `json:"state"`
		At    int64  `json:"at"`
	}{State: state, At: time.Now().UnixNano()})
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "state-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	_, wErr := tmp.Write(payload)
	cErr := tmp.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, filepath.Join(dir, "state.json"))
}
