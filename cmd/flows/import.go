package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/romanvolkov/flows/internal/exchange"
	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/paths"
)

func runImport(args []string) int {
	var path string
	var jsonOut bool
	for _, arg := range args {
		if arg == "--json" {
			jsonOut = true
			continue
		}
		if path != "" || strings.HasPrefix(arg, "-") {
			fmt.Fprintln(os.Stderr, "Usage: flows import PATH [--json]")
			return 2
		}
		path = arg
	}
	if path == "" {
		fmt.Fprintln(os.Stderr, "Usage: flows import PATH [--json]")
		return 2
	}
	home, err := paths.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	id, receipt, err := importPath(home, path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if jsonOut {
		if err := json.NewEncoder(os.Stdout).Encode(receipt); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	} else {
		fmt.Fprintln(os.Stdout, "Imported", id)
	}
	return 0
}

func importPath(home paths.Home, path string) (string, any, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if info.IsDir() {
		report := library.Validate(home, path)
		if !report.Importable() {
			var messages []string
			for _, d := range report.Diagnostics {
				messages = append(messages, d.Error())
			}
			return "", nil, fmt.Errorf("cannot import %s: %s", path, strings.Join(messages, "\n"))
		}
		receipt, err := library.Import(home, path, library.ImportOptions{})
		return receipt.Preview.ID, receipt, err
	}
	if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".flows") {
		return "", nil, fmt.Errorf("expected a package directory or .flows archive: %s", path)
	}
	receipt, err := exchange.ImportBundle(context.Background(), home, path, exchange.BundleImportOptions{DeferToolPreparation: true})
	return receipt.Preview.Manifest.EntryID, receipt, err
}
