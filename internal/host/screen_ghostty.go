//go:build ghostty

package host

import (
	"errors"

	"github.com/creack/pty"
	"github.com/romanvolkov/flows/internal/terminal"
)

func newScreen() (terminal.TerminalState, func(), error) {
	screen, err := terminal.NewGhosttyState()
	if err != nil {
		return nil, nil, err
	}
	return screen, screen.Close, nil
}

// RenderReplayFrame reconstructs a cell frame from a legacy host's ANSI replay.
func RenderReplayFrame(replay []byte, cols, rows uint16) ([]byte, error) {
	if len(replay) == 0 {
		return nil, errors.New("terminal replay is empty")
	}
	state, err := terminal.NewGhosttyState()
	if err != nil {
		return nil, err
	}
	defer state.Close()
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	if err := state.Resize(pty.Winsize{Cols: cols, Rows: rows, X: cols * 8, Y: rows * 16}); err != nil {
		return nil, err
	}
	state.Feed(replay, nil)
	return state.SnapshotFrame()
}
