//go:build !ghostty

package host

import (
	"errors"

	"github.com/romanvolkov/flows/internal/terminal"
)

func newScreen() (terminal.TerminalState, func(), error) { return nil, nil, nil }

func RenderReplayFrame([]byte, uint16, uint16) ([]byte, error) {
	return nil, errors.New("Ghostty terminal rendering is unavailable")
}
