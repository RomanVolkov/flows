package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/romanvolkov/flows/internal/client"
	"github.com/romanvolkov/flows/internal/exchange"
	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/localapi"
	"github.com/romanvolkov/flows/internal/paths"
)

const importUsage = "Usage: flows import PATH [--overwrite] [--repair] [--json]"

func runImport(args []string) int {
	var path string
	var jsonOut, overwrite, repair bool
	for _, arg := range args {
		switch arg {
		case "--json":
			jsonOut = true
		case "--overwrite":
			overwrite = true
		case "--repair":
			repair = true
		default:
			if path != "" || strings.HasPrefix(arg, "-") {
				fmt.Fprintln(os.Stderr, importUsage)
				return 2
			}
			path = arg
		}
	}
	if path == "" {
		fmt.Fprintln(os.Stderr, importUsage)
		return 2
	}
	home, err := paths.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	path, err = filepath.Abs(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	id, receipt, diagnostics, err := importPath(home, path, overwrite, repair)
	if errors.Is(err, library.ErrConflict) {
		for _, message := range diagnostics {
			fmt.Fprintln(os.Stderr, message)
		}
		fmt.Fprintln(os.Stderr, err, "— use --overwrite to replace the installed copy.")
		if len(diagnostics) > 0 {
			fmt.Fprintln(os.Stderr, "Use --repair for help with the reported dependencies.")
		}
		return 1
	}
	if err != nil {
		diagnostics = append(diagnostics, err.Error())
	}
	for _, message := range diagnostics {
		fmt.Fprintln(os.Stderr, message)
	}
	if len(diagnostics) > 0 {
		if repair {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			c, err := client.Connect(ctx, home, client.StartInstalled)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			defer c.Close()
			body, _ := json.Marshal(localapi.ImportRepairRequest{RequestID: rand.Text(), Path: path, Diagnostics: diagnostics})
			var session localapi.CreateRunResponse
			if err = c.JSON(ctx, http.MethodPost, "/v1/library/repair", string(body), &session); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			if jsonOut {
				if err = json.NewEncoder(os.Stdout).Encode(session); err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 1
				}
			} else {
				fmt.Fprintln(os.Stdout, "Opened repair agent node", session.NodeID, "in Flows.")
			}
			return 0
		}
		fmt.Fprintln(os.Stderr, "Run flows import again with --repair to open a guided agent session.")
	}
	if err != nil {
		return 1
	}
	if jsonOut {
		if err = json.NewEncoder(os.Stdout).Encode(receipt); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	} else {
		fmt.Fprintln(os.Stdout, "Imported", id)
	}
	return 0
}

func importPath(home paths.Home, path string, overwrite, repair bool) (string, any, []string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var diagnostics []string
	var daemon *client.Client
	// Validate in the daemon's environment when available, including credentials from Settings.
	if _, err := os.Stat(home.Socket()); err == nil {
		candidate := client.New(home.Socket())
		if _, err := candidate.Health(ctx); err == nil {
			daemon = candidate
		}
		defer candidate.Close()
	}
	if info.IsDir() {
		var report library.ValidationReport
		var importable bool
		if daemon != nil {
			body, _ := json.Marshal(map[string]any{"directory": path, "check_dependencies": true})
			var result struct {
				library.ValidationReport
				Importable bool `json:"importable"`
			}
			if err := daemon.JSON(ctx, http.MethodPost, "/v1/library/validate", string(body), &result); err != nil {
				return "", nil, nil, err
			}
			report, importable = result.ValidationReport, result.Importable
		} else {
			report = library.ValidateWithDependencies(ctx, home, path)
			importable = report.Importable()
		}
		for _, d := range report.Diagnostics {
			diagnostics = append(diagnostics, d.Error())
		}
		if !importable {
			return "", nil, diagnostics, fmt.Errorf("cannot import %s", path)
		}
		if repair && len(diagnostics) > 0 {
			return "", nil, diagnostics, nil
		}
		receipt, err := library.Import(home, path, library.ImportOptions{AllowOverwrite: overwrite})
		return receipt.Preview.ID, receipt, diagnostics, err
	}
	if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".flows") {
		return "", nil, nil, fmt.Errorf("expected a package directory or .flows archive: %s", path)
	}
	var preview exchange.BundlePreview
	if daemon != nil {
		body, _ := json.Marshal(map[string]string{"path": path})
		var result struct {
			exchange.BundlePreview
			Diagnostics []string `json:"diagnostics"`
		}
		err = daemon.JSON(ctx, http.MethodPost, "/v1/library/preview-archive", string(body), &result)
		preview, diagnostics = result.BundlePreview, result.Diagnostics
	} else {
		preview, diagnostics, err = exchange.CheckBundle(ctx, home, path)
	}
	if err != nil {
		return "", nil, diagnostics, err
	}
	if !preview.EngineCompatible {
		return "", nil, diagnostics, fmt.Errorf("incompatible bundle: %s", preview.Manifest.EngineCompatibility)
	}
	if repair && len(diagnostics) > 0 {
		return "", nil, diagnostics, nil
	}
	receipt, err := exchange.ImportBundle(ctx, home, path, exchange.BundleImportOptions{DeferToolPreparation: true, AllowOverwrite: overwrite})
	return receipt.Preview.Manifest.EntryID, receipt, diagnostics, err
}
