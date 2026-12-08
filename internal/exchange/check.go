package exchange

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/paths"
)

// CheckBundle inspects incoming manifests and runtime prerequisites without promoting them.
func CheckBundle(ctx context.Context, home paths.Home, path string) (BundlePreview, []string, error) {
	prev, err := PreviewBundle(home, path)
	if err != nil {
		return prev, nil, err
	}
	if !prev.EngineCompatible {
		return prev, nil, fmt.Errorf("incompatible bundle: %s", prev.Manifest.EngineCompatibility)
	}
	dir, err := os.MkdirTemp("", "flows-import-")
	if err != nil {
		return prev, nil, err
	}
	defer os.RemoveAll(dir)
	if err = prev.extract(dir); err != nil {
		return prev, nil, err
	}
	var diagnostics []string
	seen := map[string]bool{}
	add := func(message string) {
		if !seen[message] {
			diagnostics = append(diagnostics, message)
			seen[message] = true
		}
	}
	for _, pkg := range prev.Manifest.Packages {
		if pkg.Kind == "candidate" {
			continue
		}
		report := library.ValidateBundlePackage(ctx, home, filepath.Join(dir, "packages"), filepath.Join(dir, filepath.FromSlash(pkg.Path)), true)
		for _, d := range report.Diagnostics {
			d.File = strings.TrimPrefix(d.File, dir+string(filepath.Separator))
			add(d.Error())
		}
		if !report.Importable() {
			return prev, diagnostics, fmt.Errorf("cannot import %s %s", pkg.Kind, pkg.ID)
		}
	}
	for _, name := range prev.Manifest.ExternalPrerequisites.RequiredCLIs {
		if _, err := exec.LookPath(name); err != nil {
			add("Required executable unavailable: " + name)
		}
	}
	for _, account := range prev.Manifest.ExternalPrerequisites.ProviderAccounts {
		if name, ok := strings.CutPrefix(account, "env:"); ok && os.Getenv(name) == "" {
			add("Required environment variable is missing: " + name)
		}
	}
	return prev, diagnostics, nil
}
