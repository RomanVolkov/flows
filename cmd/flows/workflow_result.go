package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/romanvolkov/flows/internal/client"
	"github.com/romanvolkov/flows/internal/localapi"
)

const (
	envWorkflowSocket = "FLOWS_WORKFLOW_SOCKET"
	envAttemptID      = "FLOWS_ATTEMPT_ID"
	envAttemptToken   = "FLOWS_ATTEMPT_TOKEN"
)

func runWorkflowResult(path string) int {
	return runWorkflowResultWithIO(path, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
}

func runWorkflowResultWithIO(path string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if err := submitWorkflowResultWithIO(path, stdin, getenv); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, "Workflow result saved.")
	return 0
}

func submitWorkflowResult(path string) error {
	return submitWorkflowResultWithIO(path, os.Stdin, os.Getenv)
}

func submitWorkflowResultWithIO(path string, stdin io.Reader, getenv func(string) string) error {
	socket := getenv(envWorkflowSocket)
	attempt := getenv(envAttemptID)
	token := getenv(envAttemptToken)
	var missing []string
	if socket == "" {
		missing = append(missing, envWorkflowSocket)
	}
	if attempt == "" {
		missing = append(missing, envAttemptID)
	}
	if token == "" {
		missing = append(missing, envAttemptToken)
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing workflow callback environment (%s): workflow result submission requires an active workflow harness", strings.Join(missing, ", "))
	}

	reader := stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open result file: %w", err)
		}
		defer file.Close()
		reader = file
	}
	raw, err := io.ReadAll(io.LimitReader(reader, localapi.MaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read result JSON: %w", err)
	}
	if len(raw) > localapi.MaxBodyBytes {
		return fmt.Errorf("invalid result output: payload exceeds %d bytes", localapi.MaxBodyBytes)
	}
	var output json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&output); err != nil {
		return fmt.Errorf("invalid result output: read result JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("invalid result output: unexpected trailing data after JSON value")
	}

	body, err := json.Marshal(map[string]any{"attempt_id": attempt, "token": token, "output": output})
	if err != nil {
		return fmt.Errorf("encode result request: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	api := client.New(socket)
	defer api.Close()
	var receipt struct {
		Status    string `json:"status"`
		State     string `json:"state"`
		AttemptID string `json:"attempt_id"`
		EventID   string `json:"event_id"`
		Digest    string `json:"digest"`
		SavedAt   int64  `json:"saved_at"`
	}
	if err := api.JSON(ctx, http.MethodPost, "/v1/workflows/result", string(body), &receipt); err != nil {
		return classifyWorkflowResultError(socket, err)
	}
	return nil
}

func classifyWorkflowResultError(socket string, err error) error {
	var apiErr *localapi.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "invalid_attempt":
			return fmt.Errorf("workflow result authorization rejected (%s): %s", apiErr.Code, apiErr.Message)
		case "invalid_result":
			return fmt.Errorf("workflow result invalid output (%s): %s", apiErr.Code, apiErr.Message)
		case "result_already_submitted":
			return fmt.Errorf("workflow result conflict (%s): %s", apiErr.Code, apiErr.Message)
		default:
			return fmt.Errorf("workflow result rejected (%s): %s", apiErr.Code, apiErr.Message)
		}
	}
	return fmt.Errorf("workflow result socket connection failed (%s): %w", socket, err)
}
