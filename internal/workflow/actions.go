package workflow

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/romanvolkov/flows/internal/catalog"
	sdk "github.com/romanvolkov/flows/sdk/go"
	"golang.org/x/mod/modfile"
)

type ActionsSpec struct {
	Module string `json:"module" yaml:"module"`
}

func (d *Definition) IsPrivateOperation(id string) bool {
	return d.Actions != nil && strings.HasPrefix(id, sdk.ActionsID+".")
}

// ActionModule reads a module's static contract without running package code.
func (d *Definition) ActionModule() (string, sdk.ActionContract, error) {
	var empty sdk.ActionContract
	if d.Actions == nil {
		return "", empty, fmt.Errorf("no workflow actions module")
	}
	path := filepath.FromSlash(d.Actions.Module)
	if !filepath.IsLocal(path) || filepath.Clean(path) == "." || strings.Contains("/"+filepath.ToSlash(path)+"/", "/../") {
		return "", empty, fmt.Errorf("actions.module must name a relative subdirectory")
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(d.File))
	if err != nil {
		return "", empty, err
	}
	dir := root
	for _, part := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if err != nil {
			return "", empty, err
		}
		if !info.IsDir() {
			return "", empty, fmt.Errorf("action module path %q must be a directory without symlinks", dir)
		}
	}
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("action module contains a non-regular file %q", path)
		}
		return err
	}); err != nil {
		return "", empty, err
	}
	modPath := filepath.Join(dir, "go.mod")
	rawMod, err := os.ReadFile(modPath)
	if err != nil {
		return "", empty, err
	}
	module, err := modfile.Parse(modPath, rawMod, nil)
	if err != nil {
		return "", empty, err
	}
	for _, replacement := range module.Replace {
		if replacement.New.Version == "" && replacement.Old.Path != sdk.GoModule &&
			!filepath.IsLocal(filepath.FromSlash(replacement.New.Path)) {
			return "", empty, fmt.Errorf("go.mod replace target %q is outside the action module", replacement.New.Path)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return "", empty, err
	}
	hasSource := false
	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), ".go") && !strings.HasSuffix(file.Name(), "_test.go") {
			hasSource = true
			break
		}
	}
	if !hasSource {
		return "", empty, fmt.Errorf("action module requires Go source at its root")
	}
	data, err := os.ReadFile(filepath.Join(dir, "actions.json"))
	if err != nil {
		return "", empty, err
	}
	contract, err := sdk.ParseActionContract(data)
	return dir, contract, err
}

type describeOperation func(string) (catalog.OperationDescriptor, error)

// operationResolver loads the private contract once for a definition.
func (d *Definition) operationResolver(reg *catalog.Registry) (describeOperation, error) {
	private := make(map[string]catalog.OperationDescriptor)
	if d.Actions != nil {
		_, contract, err := d.ActionModule()
		if err != nil {
			return nil, err
		}
		for _, op := range contract.Operations {
			private[op.ID] = catalog.OperationDescriptor{
				ID: op.ID, Version: d.Version, ExecutionKind: catalog.ExecPlugin, Enabled: true,
				Description: op.Description, ReadOnly: op.ReadOnly, InputSchema: op.InputSchema,
				OutputSchema: op.OutputSchema, Milestones: op.Milestones,
			}
		}
	}
	return func(id string) (catalog.OperationDescriptor, error) {
		if !d.IsPrivateOperation(id) {
			op, _, err := reg.Describe(id)
			return op, err
		}
		if op, found := private[id]; found {
			return op, nil
		}
		return catalog.OperationDescriptor{}, fmt.Errorf("operation %q is missing from actions.json", id)
	}, nil
}

// ContainsActions reports whether the package has an action-owning definition.
func ContainsActions(root string) bool {
	errFound := fmt.Errorf("found actions")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return err
		}
		def, diags := ParseFile(path)
		if len(diags) == 0 && def != nil && def.Schema == "flows/v2" && def.Actions != nil {
			return errFound
		}
		return nil
	})
	return err == errFound
}
