//go:build production

package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/romanvolkov/flows/internal/catalog"
	"github.com/romanvolkov/flows/internal/exchange"
	"github.com/romanvolkov/flows/internal/library"
	runtime "github.com/wailsapp/wails/v2/pkg/runtime"
)

func (a *App) archiveRequest(action, payload string) (string, error) {
	filters := []runtime.FileFilter{{DisplayName: "Flows workflow archive", Pattern: "*.flows"}}
	var result any
	switch action {
	case "choosePackageFolder":
		path, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{Title: "Choose workflow or tool folder"})
		if err != nil {
			return "", err
		}
		result = path
	case "chooseArchive":
		path, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{Title: "Import workflow archive", Filters: filters})
		if err != nil {
			return "", err
		}
		result = path
	case "exportArchive":
		idx, err := library.Scan(a.home, nil)
		if err != nil {
			return "", err
		}
		reg := catalog.NewRegistry()
		if err := reg.RegisterBuiltins(); err != nil {
			return "", err
		}
		opts := exchange.ExportOptions{Catalog: reg, WorkflowDirs: map[string]string{}, ToolDirs: map[string]string{}, SDKDir: filepath.Join(a.home.Spec(), "v1", "sdk", "go")}
		for _, entry := range idx.Entries {
			if entry.Kind == library.KindWorkflow {
				opts.WorkflowDirs[entry.ID] = entry.Path
				continue
			}
			pkg, err := library.ParseToolManifest(entry.Path, entry.Origin, entry.Digest, true)
			if err == nil {
				if err := reg.RegisterPackage(pkg); err != nil {
					return "", err
				}
				opts.ToolDirs[entry.ID] = entry.Path
			}
		}
		dir, ok := opts.WorkflowDirs[payload]
		if !ok {
			return "", fmt.Errorf("unknown workflow %q", payload)
		}
		path, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{Title: "Export workflow", DefaultFilename: payload + ".flows", Filters: filters})
		if err != nil {
			return "", err
		}
		if path != "" {
			if !strings.EqualFold(filepath.Ext(path), ".flows") {
				return "", fmt.Errorf("choose a filename ending in .flows")
			}
			if _, err = exchange.Export(dir, path, opts); err != nil {
				return "", err
			}
		}
		result = path
	case "previewArchive":
		preview, err := exchange.PreviewBundle(a.home, payload)
		if err != nil {
			return "", err
		}
		result = preview
	case "importArchive":
		receipt, err := exchange.ImportBundle(a.ctx, a.home, payload, exchange.BundleImportOptions{DeferToolPreparation: true})
		if err != nil {
			return "", err
		}
		result = receipt.Preview.Manifest.EntryID
	}
	data, err := json.Marshal(result)
	return string(data), err
}
