package main

import (
	"os"
	"path/filepath"
	"strings"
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
		if id, _, _, err := importPath(home, path, false, false); err != nil || id != "demo" {
			t.Fatalf("import %q: %q, %v", path, id, err)
		}
	}
	write(definition + "description: changed\n")
	if _, _, _, err := importPath(home, dir, false, false); err == nil {
		t.Fatal("overwrote conflicting package")
	}
	if _, _, _, err := importPath(home, dir, true, false); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := importPath(home, archive, true, false); err != nil {
		t.Fatal(err)
	}
	write("schema: wrong\n")
	if _, _, _, err := importPath(home, dir, false, false); err == nil {
		t.Fatal("accepted invalid package")
	}
}

func TestRepairChecksIncomingRevisionsWithoutReplacingInstalledPackage(t *testing.T) {
	t.Setenv("FLOWS_HOME", filepath.Join(t.TempDir(), "flows"))
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	manifest := filepath.Join(dir, "workflow.yaml")
	definition := "schema: flows/v1\nid: demo\nversion: 1.0.0\nnodes:\n  run:\n    uses: core.command\n    with:\n      command: "
	installed := definition + "echo\n"
	if err := os.WriteFile(manifest, []byte(installed), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := importPath(home, dir, false, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(definition+"flows-absent-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reg := catalog.NewRegistry()
	if err := reg.RegisterBuiltins(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "demo.flows")
	if _, err := exchange.Export(dir, archive, exchange.ExportOptions{Catalog: reg}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{archive, dir} {
		_, receipt, d, err := importPath(home, path, true, true)
		if err != nil || receipt != nil || len(d) != 1 || !strings.Contains(d[0], "flows-absent-fixture") {
			t.Fatalf("repair preview %s: %v %v %v", path, receipt, d, err)
		}
		raw, err := os.ReadFile(filepath.Join(home.Workflows(), "demo", "workflow.yaml"))
		if err != nil || string(raw) != installed {
			t.Fatalf("installed workflow changed: %s %v", raw, err)
		}
	}
}
