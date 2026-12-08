package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/romanvolkov/flows/internal/catalog"
)

func TestPrivateActionsResolvePerDefinition(t *testing.T) {
	root := t.TempDir()
	write := func(name, data string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	module := func(dir, readOnly string) {
		write(filepath.Join(dir, "go.mod"), "module actions\n")
		write(filepath.Join(dir, "main.go"), "package main\nfunc init() { panic(\"static validation ran code\") }")
		write(filepath.Join(dir, "actions.json"), `{"operations":[{"id":"local.read","read_only":`+readOnly+`}]}`)
	}
	module("actions", "false")
	module("child/actions", "true")
	parentFile := write("workflow.yaml", `schema: flows/v2
id: parent
version: 1.0.0
actions: {module: ./actions}
nodes:
  first: {uses: local.read}
  nested: {workflow: ./child}
`)
	childFile := write("child/workflow.yaml", `schema: flows/v2
id: child
version: 1.0.0
actions: {module: ./actions}
nodes:
  second: {uses: local.read}
`)
	parent, diags := ParseFile(parentFile)
	if len(diags) != 0 {
		t.Fatal(diags)
	}
	child, diags := ParseFile(childFile)
	if len(diags) != 0 {
		t.Fatal(diags)
	}
	reg := catalog.NewRegistry()
	if err := reg.RegisterPackage(catalog.PackageProvenance{
		PackageID: "local", Namespace: "local", Version: "1.0.0", Enabled: true,
		Operations: []catalog.OperationDescriptor{{ID: "local.shared", ExecutionKind: catalog.ExecPlugin}},
	}); err != nil {
		t.Fatal(err)
	}
	loader := func(_ *Definition, _ string) (*Definition, error) { return child, nil }
	if _, diags := CompileWithLoader(parent, reg, loader); len(diags) != 0 {
		t.Fatal(diags)
	}
	resolver := func(def *Definition) describeOperation {
		t.Helper()
		describe, err := def.operationResolver(reg)
		if err != nil {
			t.Fatal(err)
		}
		return describe
	}
	describeParent := resolver(parent)
	parentOp, err := describeParent("local.read")
	if err != nil || parentOp.ReadOnly {
		t.Fatalf("parent action = %+v, %v", parentOp, err)
	}
	childOp, err := resolver(child)("local.read")
	if err != nil || !childOp.ReadOnly {
		t.Fatalf("child action = %+v, %v", childOp, err)
	}
	if _, err := describeParent("local.shared"); err == nil {
		t.Fatal("private lookup fell back to the shared catalog")
	}
	legacy := Definition{Schema: "flows/v1"}
	if _, err := resolver(&legacy)("local.shared"); err != nil {
		t.Fatal(err)
	}
	write("actions/go.mod", "module actions\nreplace example.com/escape => ../child\n")
	if _, _, err := parent.ActionModule(); err == nil || !strings.Contains(err.Error(), "outside the action module") {
		t.Fatalf("escaping replace returned %v", err)
	}
}
