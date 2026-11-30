package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestRunServeSpecStdinRejectsUnsupportedVersion(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(write, `{"protocol":77,"session_id":"s","attempt_id":"a","state_dir":"/tmp/s","socket_path":"/tmp/s.sock","command":"/bin/cat"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = read
	t.Cleanup(func() {
		os.Stdin = oldStdin
		_ = read.Close()
	})

	err = runServe([]string{"--spec-stdin"})
	if err == nil || !strings.Contains(err.Error(), "unsupported host process protocol 77") {
		t.Fatalf("runServe error = %v, want unsupported protocol error", err)
	}
}

func TestRunServeSpecStdinRejectsCommandArguments(t *testing.T) {
	if err := runServe([]string{"--spec-stdin", "/bin/cat"}); err == nil || !strings.Contains(err.Error(), "does not accept a command") {
		t.Fatalf("runServe error = %v, want positional command rejection", err)
	}
}
