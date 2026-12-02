package workflow_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/catalog"
	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/workflow"
)

func TestPluginTimeoutManifestsAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	manifest := "schema: flows/tool/v1\nid: demo\nversion: 1.0.0\noperations:\n  - id: demo.prepare\n    description: Prepare checkout\n    execution_kind: plugin\n"
	parseTool := func(field string) (catalog.PackageProvenance, error) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(manifest+field), 0600); err != nil {
			t.Fatal(err)
		}
		return library.ParseToolManifest(dir, "user", "", true)
	}
	for _, value := range []string{"0s", "-1m", "tomorrow", "5", "null"} {
		if _, err := parseTool("    timeout: " + value + "\n"); err == nil {
			t.Errorf("accepted tool timeout %s", value)
		}
	}
	tool, err := parseTool("    timeout: 5m\n")
	if err != nil {
		t.Fatal(err)
	}
	reg := catalog.NewRegistry()
	if err := reg.RegisterPackage(tool); err != nil {
		t.Fatal(err)
	}
	base := "schema: flows/v1\nid: review\nversion: 1.0.0\nnodes:\n  prepare:\n    uses: demo.prepare\n"
	for _, value := range []string{"0s", "-1m", "tomorrow", "5", "null"} {
		if _, diags := workflow.ParseBytes("workflow.yaml", []byte(base+"    timeout: "+value+"\n")); len(diags) == 0 {
			t.Errorf("accepted node timeout %s", value)
		}
	}
	for _, tc := range []struct {
		field string
		want  time.Duration
	}{{"", 5 * time.Minute}, {"    timeout: 250ms\n", 250 * time.Millisecond}, {"    timeout: 2h30m\n", 150 * time.Minute}} {
		def, diags := workflow.ParseBytes("workflow.yaml", []byte(base+tc.field))
		if len(diags) > 0 {
			t.Fatal(diags)
		}
		compiled, diags := workflow.Compile(def, reg, nil)
		if len(diags) > 0 {
			t.Fatal(diags)
		}
		snap, err := workflow.CreateSnapshot(dir, compiled, reg, nil)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		var restored workflow.LaunchSnapshot
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		if got := time.Duration(restored.Compiled.PluginTimeouts["prepare"]); got != tc.want {
			t.Fatalf("timeout %v, want %v", got, tc.want)
		}
	}
}
