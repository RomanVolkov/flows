package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/romanvolkov/flows/internal/localapi"
)

func TestWorkflowResultMissingVariables(t *testing.T) {
	const secretToken = "super-secret-attempt-token-12345"
	const payloadBody = `{"approved":true,"item_id":"sensitive-item-999"}`

	cases := []struct {
		name        string
		env         map[string]string
		wantMissing []string
		wantAbsent  []string
	}{
		{
			name:        "all missing",
			env:         map[string]string{},
			wantMissing: []string{envWorkflowSocket, envAttemptID, envAttemptToken},
		},
		{
			name: "missing socket",
			env: map[string]string{
				envAttemptID:    "att-1",
				envAttemptToken: secretToken,
			},
			wantMissing: []string{envWorkflowSocket},
			wantAbsent:  []string{envAttemptID, envAttemptToken},
		},
		{
			name: "missing attempt id",
			env: map[string]string{
				envWorkflowSocket: "/tmp/flows.sock",
				envAttemptToken:   secretToken,
			},
			wantMissing: []string{envAttemptID},
			wantAbsent:  []string{envWorkflowSocket, envAttemptToken},
		},
		{
			name: "missing attempt token",
			env: map[string]string{
				envWorkflowSocket: "/tmp/flows.sock",
				envAttemptID:      "att-1",
			},
			wantMissing: []string{envAttemptToken},
			wantAbsent:  []string{envWorkflowSocket, envAttemptID},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWorkflowResultWithIO("-", strings.NewReader(payloadBody), &stdout, &stderr, func(k string) string {
				return tc.env[k]
			})
			if code != 1 {
				t.Fatalf("exit code = %d, want 1", code)
			}
			if stdout.Len() != 0 {
				t.Fatalf("unexpected stdout: %q", stdout.String())
			}
			msg := stderr.String()
			if !strings.Contains(msg, "missing workflow callback environment") {
				t.Fatalf("expected missing-env classification, got %q", msg)
			}
			for _, name := range tc.wantMissing {
				if !strings.Contains(msg, name) {
					t.Fatalf("expected missing variable %s in %q", name, msg)
				}
			}
			for _, name := range tc.wantAbsent {
				if strings.Contains(msg, name) {
					t.Fatalf("did not expect present variable %s in %q", name, msg)
				}
			}
			if strings.Contains(msg, secretToken) {
				t.Fatalf("token value leaked in diagnostic: %q", msg)
			}
			if strings.Contains(msg, "sensitive-item-999") {
				t.Fatalf("output body leaked in diagnostic: %q", msg)
			}
		})
	}
}

func TestWorkflowResultTransportAndReceiverResponses(t *testing.T) {
	const secretToken = "secret-token-xyz-987"
	const payloadBody = `{"approved":true,"item_id":"item-secret-body"}`

	t.Run("socket connection failure", func(t *testing.T) {
		missingSock := filepath.Join(t.TempDir(), "missing.sock")
		var stdout, stderr bytes.Buffer
		code := runWorkflowResultWithIO("-", strings.NewReader(payloadBody), &stdout, &stderr, func(k string) string {
			switch k {
			case envWorkflowSocket:
				return missingSock
			case envAttemptID:
				return "att-1"
			case envAttemptToken:
				return secretToken
			}
			return ""
		})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		msg := stderr.String()
		if !strings.Contains(msg, "socket connection failed") {
			t.Fatalf("expected socket failure classification, got %q", msg)
		}
		if strings.Contains(msg, secretToken) || strings.Contains(msg, "item-secret-body") {
			t.Fatalf("sensitive values leaked in diagnostic: %q", msg)
		}
	})

	t.Run("invalid local json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWorkflowResultWithIO("-", strings.NewReader(`{"approved":true`), &stdout, &stderr, func(k string) string {
			switch k {
			case envWorkflowSocket:
				return "/tmp/unused.sock"
			case envAttemptID:
				return "att-1"
			case envAttemptToken:
				return secretToken
			}
			return ""
		})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		msg := stderr.String()
		if !strings.Contains(msg, "invalid result output") {
			t.Fatalf("expected invalid output classification, got %q", msg)
		}
		if strings.Contains(msg, secretToken) {
			t.Fatalf("token leaked in diagnostic: %q", msg)
		}
	})

	// Spin up a real Unix domain socket receiver to test authorization, validation, conflict, and saved result.
	// Use /tmp directly to stay well under macOS 104-byte Unix socket path limit.
	sockDir, err := os.MkdirTemp("/tmp", "flows-cli-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "flows.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var nextStatus int
	var nextBody any
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/workflows/result" || r.Method != http.MethodPost {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(nextStatus)
			_ = json.NewEncoder(w).Encode(nextBody)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	env := func(k string) string {
		switch k {
		case envWorkflowSocket:
			return sockPath
		case envAttemptID:
			return "att-1"
		case envAttemptToken:
			return secretToken
		}
		return ""
	}

	receiverCases := []struct {
		name       string
		status     int
		body       any
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "rejected authorization",
			status:     http.StatusForbidden,
			body:       localapi.Error{Code: "invalid_attempt", Message: "result is outside the active attempt"},
			wantCode:   1,
			wantStderr: "authorization rejected (invalid_attempt)",
		},
		{
			name:       "invalid output from receiver",
			status:     http.StatusUnprocessableEntity,
			body:       localapi.Error{Code: "invalid_result", Message: "missing required field approved"},
			wantCode:   1,
			wantStderr: "invalid output (invalid_result)",
		},
		{
			name:       "conflicting resubmission",
			status:     http.StatusConflict,
			body:       localapi.Error{Code: "result_already_submitted", Message: "the attempt has already submitted a result"},
			wantCode:   1,
			wantStderr: "conflict (result_already_submitted)",
		},
		{
			name:       "saved result",
			status:     http.StatusOK,
			body:       map[string]string{"status": "saved"},
			wantCode:   0,
			wantStdout: "Workflow result saved.",
		},
	}

	for _, tc := range receiverCases {
		t.Run(tc.name, func(t *testing.T) {
			nextStatus = tc.status
			nextBody = tc.body
			var stdout, stderr bytes.Buffer
			code := runWorkflowResultWithIO("-", strings.NewReader(payloadBody), &stdout, &stderr, env)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr=%q)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.wantStderr)
			}
			combined := stdout.String() + stderr.String()
			if strings.Contains(combined, secretToken) || strings.Contains(combined, "item-secret-body") {
				t.Fatalf("sensitive data leaked in output: %q", combined)
			}
		})
	}
}
