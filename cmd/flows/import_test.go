package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/romanvolkov/flows/internal/catalog"
	"github.com/romanvolkov/flows/internal/exchange"
	"github.com/romanvolkov/flows/internal/paths"
)

func TestImportDirectoryAndArchive(t *testing.T) {
	t.Setenv("FLOWS_HOME", filepath.Join(t.TempDir(), "flows home"))
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	manifest := filepath.Join(dir, "workflow.yaml")
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(manifest, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	definition := "schema: flows/v1\nid: demo\nversion: 1.0.0\nnodes:\n  run:\n    uses: core.command\n"
	write(definition)
	reg := catalog.NewRegistry()
	if err := reg.RegisterBuiltins(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "demo.flows")
	if _, err := exchange.Export(dir, archive, exchange.ExportOptions{Catalog: reg}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{archive, dir} {
		if id, _, err := importPath(home, path); err != nil || id != "demo" {
			t.Fatalf("import %q: %q, %v", path, id, err)
		}
	}
	write(definition + "description: changed\n")
	if _, _, err := importPath(home, dir); err == nil {
		t.Fatal("overwrote conflicting package")
	}
	write("schema: wrong\n")
	if _, _, err := importPath(home, dir); err == nil {
		t.Fatal("accepted invalid package")
	}
}
