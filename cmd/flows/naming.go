package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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
