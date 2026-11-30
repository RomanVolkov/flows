package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/romanvolkov/flows/internal/host"
)

const hostStartupClaimVersion = 1

type hostStartupClaim struct {
	Version   int    `json:"version"`
	SessionID string `json:"session_id"`
	AttemptID string `json:"attempt_id"`
	State     string `json:"state"`
	CreatedAt int64  `json:"created_at"`
}

func hostStartupClaimPath(stateDir string) string {
	return filepath.Join(stateDir, "startup.json")
}

func readHostStartupClaim(stateDir string) (hostStartupClaim, error) {
	data, err := os.ReadFile(hostStartupClaimPath(stateDir))
	if err != nil {
		return hostStartupClaim{}, err
	}
	var claim hostStartupClaim
	if err := json.Unmarshal(data, &claim); err != nil {
		return hostStartupClaim{}, fmt.Errorf("decode host startup claim: %w", err)
	}
	if claim.Version != hostStartupClaimVersion || claim.SessionID == "" || claim.AttemptID == "" || (claim.State != "" && claim.State != "starting" && claim.State != "lost") {
		return hostStartupClaim{}, errors.New("host startup claim is incomplete or unsupported")
	}
	return claim, nil
}

// claimHostStartup creates a durable marker before flows-host is spawned. If
// the daemon dies before host.json is written, the next daemon waits for the
// claimed launch instead of deleting its socket or starting a duplicate.
func claimHostStartup(stateDir string, intent LaunchIntent) (bool, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return false, err
	}
	if claim, err := readHostStartupClaim(stateDir); err == nil {
		if claim.SessionID != intent.SessionID || claim.AttemptID != intent.AttemptID {
			return false, errors.New("host startup claim does not match the committed launch intent")
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	claim := hostStartupClaim{Version: hostStartupClaimVersion, SessionID: intent.SessionID, AttemptID: intent.AttemptID, State: "starting", CreatedAt: time.Now().UnixNano()}
	if err := writeHostStartupClaim(stateDir, claim, true); err != nil {
		if errors.Is(err, os.ErrExist) {
			return claimHostStartup(stateDir, intent)
		}
		return false, err
	}
	return true, nil
}

func writeHostStartupClaim(stateDir string, claim hostStartupClaim, exclusive bool) error {
	file, err := os.CreateTemp(stateDir, ".startup-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary host startup claim: %w", err)
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return err
	}
	if err := json.NewEncoder(file).Encode(claim); err != nil {
		_ = file.Close()
		return fmt.Errorf("write host startup claim: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync host startup claim: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close host startup claim: %w", err)
	}
	path := hostStartupClaimPath(stateDir)
	if exclusive {
		err = os.Link(tempPath, path)
	} else {
		err = os.Rename(tempPath, path)
	}
	if err != nil {
		return err
	}
	dir, err := os.Open(stateDir)
	if err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func markHostStartupClaimLost(stateDir string) error {
	claim, err := readHostStartupClaim(stateDir)
	if err != nil {
		return err
	}
	claim.State = "lost"
	return writeHostStartupClaim(stateDir, claim, false)
}

func waitForClaimedHost(ctx context.Context, stateDir, outboxRoot string) (host.Inspection, error) {
	initial, err := host.InspectHost(stateDir, outboxRoot)
	if err != nil {
		return initial, fmt.Errorf("inspect claimed host startup: %w", err)
	}
	if initial.Health != host.HealthMissing {
		return initial, nil
	}
	if claim, err := readHostStartupClaim(stateDir); err == nil && claim.State == "lost" {
		return host.Inspection{Health: host.HealthLost, Record: host.Record{SessionID: claim.SessionID, AttemptID: claim.AttemptID, Status: "lost"}}, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var last host.Inspection
	for {
		insp, err := host.InspectHost(stateDir, outboxRoot)
		if err != nil {
			return insp, fmt.Errorf("inspect claimed host startup: %w", err)
		}
		if insp.Health == host.HealthLive || insp.Health == host.HealthExited {
			return insp, nil
		}
		if insp.Health == host.HealthLost {
			last = insp
			if host.VerifyProcess(insp.Record.Host) != nil || host.VerifyProcess(insp.Record.Child) != nil {
				return insp, nil
			}
		}
		select {
		case <-waitCtx.Done():
			if last.Health == host.HealthLost {
				return last, nil
			}
			return host.Inspection{}, fmt.Errorf("host startup claim is still active but no durable host identity appeared: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func removeHostStartupClaim(stateDir string) {
	_ = os.Remove(hostStartupClaimPath(stateDir))
}
