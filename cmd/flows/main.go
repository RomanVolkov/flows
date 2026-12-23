package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/romanvolkov/flows/internal/catalog"
	"github.com/romanvolkov/flows/internal/cli"
	"github.com/romanvolkov/flows/internal/client"
	"github.com/romanvolkov/flows/internal/command"
	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/plugin"
)

func main() {
	os.Exit(run())
}

func run() int {
	args := os.Args[1:]
	if len(args) >= 3 && args[0] == "bridge" && args[1] == "naming-reply" {
		recordNamingReply(args[2], args[3:])
		return 0
	}
	if len(args) >= 4 && args[0] == "bridge" && args[1] == "agent-state" {
		recordAgentState(args[2], args[3])
		return 0
	}
	if len(args) >= 4 && args[0] == "bridge" && args[1] == "codex-notify" {
		recordCodexNotify(args[2], args[3], args[4:])
		return 0
	}
	if len(args) == 2 && args[0] == "usage" && args[1] == "agy-link" {
		recordAgyUsageLink()
		return 0
	}
	if len(args) == 3 && args[0] == "bridge" && args[1] == "result" {
		return runWorkflowResult(args[2])
	}
	if len(args) > 0 && args[0] == "import" {
		return runImport(args[1:])
	}
	if len(args) == 2 && args[0] == "sdk" && args[1] == "path" {
		home, err := paths.Resolve()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Fprintln(os.Stdout, home.SDKPath())
		return 0
	}
	if len(args) >= 2 && args[0] == "validate" {
		return runValidate(args[1:])
	}
	if len(args) >= 2 && args[0] == "spec" {
		return runSpec(args[1:])
	}
	if len(args) >= 2 && args[0] == "catalog" {
		return runCatalog(args[1:])
	}
	if len(args) >= 2 && args[0] == "workflow" {
		return runWorkflow(args[1:])
	}
	if len(args) == 1 {
		switch args[0] {
		case "install-bundled":
			if err := installBundled(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		case "status", "shutdown":
			if err := service(args[0]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		case "--help", "-h":
			fmt.Fprintln(os.Stdout, "Usage: flows {version|status|shutdown|sdk path|import PATH [--overwrite] [--repair] [--json]|validate DIRECTORY [--json] [--check-dependencies] [--summary]|workflow list|run ID --inputs-json JSON|catalog list|describe ID|spec show TOPIC}")
			return 0
		}
	}
	return command.Run("flows", args, os.Stdout, os.Stderr)
}

func installBundled() error {
	home, err := paths.Resolve()
	if err != nil {
		return err
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	bin, err = filepath.EvalSymlinks(bin)
	if err != nil {
		return err
	}
	return library.InstallBundled(home, filepath.Dir(filepath.Dir(bin)))
}

func runCatalog(args []string) int {
	home, err := paths.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	reg := catalog.NewRegistry()
	if err := reg.RegisterBuiltins(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if snap, err := library.Scan(home, nil); err == nil {
		activated := make(map[string]bool)
		tools, err := plugin.NewRegistry(home).ListActive()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		for _, tool := range tools {
			activated[tool.ToolID] = true
		}
		_ = library.PublishTools(snap, reg, activated)
	}
	jsonOut := false
	for _, arg := range args {
		if arg == "--json" {
			jsonOut = true
		}
	}
	switch args[0] {
	case "list":
		result := reg.Search("", true)
		if jsonOut {
			if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		for _, op := range result.Operations {
			fmt.Fprintf(os.Stdout, "%-32s %s\n", op.ID, op.Description)
		}
		return 0
	case "describe":
		if len(args) < 2 || args[1] == "--json" {
			fmt.Fprintln(os.Stderr, "Usage: flows catalog describe OPERATION_ID [--json]")
			return 2
		}
		op, pkg, err := reg.Describe(args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		result := struct {
			Operation catalog.OperationDescriptor `json:"operation"`
			Package   catalog.PackageProvenance   `json:"package"`
		}{Operation: op, Package: pkg}
		if jsonOut {
			if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		} else {
			fmt.Fprintf(os.Stdout, "%s\n%s\npackage: %s %s\n", op.ID, op.Description, pkg.PackageID, pkg.Version)
		}
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: flows catalog {list [--json]|describe OPERATION_ID [--json]}")
		return 2
	}
}

func runValidate(args []string) int {
	dir := ""
	jsonOut, checkDependencies, summaryOut := false, false, false
	for _, a := range args {
		if a == "--json" {
			jsonOut = true
		} else if a == "--check-dependencies" {
			checkDependencies = true
		} else if a == "--summary" {
			summaryOut = true
		} else if dir == "" {
			dir = a
		}
	}
	if dir == "" {
		fmt.Fprintln(os.Stderr, "Usage: flows validate DIRECTORY [--json] [--check-dependencies] [--summary]")
		return 2
	}
	home, err := paths.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var rep library.ValidationReport
	if checkDependencies {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rep = library.ValidateWithDependencies(ctx, home, dir)
	} else {
		rep = library.Validate(home, dir)
	}
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	} else {
		if summaryOut {
			fmt.Fprintln(os.Stdout, rep.Summary)
		} else if rep.Valid {
			fmt.Fprintf(os.Stdout, "valid %s: %s\n", rep.Kind, rep.ID)
		}
		for _, d := range rep.Diagnostics {
			fmt.Fprintln(os.Stderr, d.Error())
		}
	}
	if rep.Valid {
		return 0
	}
	return 1
}

func runWorkflow(args []string) int {
	if len(args) == 1 && args[0] == "list" {
		home, err := paths.Resolve()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := client.Connect(ctx, home, client.StartInstalled)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer c.Close()
		var result struct {
			Workflows []struct {
				ID          string `json:"id"`
				Description string `json:"description"`
				Digest      string `json:"digest"`
			} `json:"workflows"`
		}
		if err := c.JSON(ctx, "GET", "/v1/workflows", "", &result); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		for _, wf := range result.Workflows {
			fmt.Fprintf(os.Stdout, "%s\t%s\n", wf.ID, wf.Description)
		}
		return 0
	}
	if len(args) < 2 || args[0] != "run" {
		fmt.Fprintln(os.Stderr, "Usage: flows workflow list | run ID --inputs-json JSON [--work-dir DIR]")
		return 2
	}
	id := args[1]
	inputsRaw, workDir := "", ""
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--inputs-json":
			i++
			if i >= len(args) {
				fmt.Fprintln(os.Stderr, "--inputs-json requires a JSON object")
				return 2
			}
			inputsRaw = args[i]
		case "--work-dir":
			i++
			if i >= len(args) {
				fmt.Fprintln(os.Stderr, "--work-dir requires a directory")
				return 2
			}
			workDir = args[i]
		default:
			fmt.Fprintf(os.Stderr, "unknown workflow run option %q\n", args[i])
			return 2
		}
	}
	inputs := map[string]any{}
	if inputsRaw != "" {
		if err := json.Unmarshal([]byte(inputsRaw), &inputs); err != nil {
			fmt.Fprintf(os.Stderr, "invalid --inputs-json: %v\n", err)
			return 2
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	parent := os.Getenv("FLOWS_NODE_ID")
	home, err := paths.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := client.Connect(ctx, home, client.StartInstalled)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer c.Close()
	var listing struct {
		Workflows []struct {
			ID     string `json:"id"`
			Digest string `json:"digest"`
		} `json:"workflows"`
	}
	if err := c.JSON(ctx, "GET", "/v1/workflows", "", &listing); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	digest := ""
	for _, wf := range listing.Workflows {
		if wf.ID == id {
			digest = wf.Digest
			break
		}
	}
	if digest == "" {
		fmt.Fprintf(os.Stderr, "workflow %q is unavailable or invalid\n", id)
		return 1
	}
	requestBytes := make([]byte, 16)
	if _, err := rand.Read(requestBytes); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	request := map[string]any{"request_id": hex.EncodeToString(requestBytes), "workflow_id": id, "expected_digest": digest, "work_dir": workDir, "inputs": inputs}
	if parent != "" {
		request["parent_node_id"] = parent
	}
	body, err := json.Marshal(request)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var run map[string]any
	if err := c.JSON(ctx, "POST", "/v1/workflows/run", string(body), &run); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if parent != "" {
		fmt.Fprintf(os.Stdout, "Started workflow %s beneath harness node %s\n", id, parent)
	} else {
		fmt.Fprintf(os.Stdout, "Started workflow %s\n", id)
	}
	if root, ok := run["node_id"]; ok {
		fmt.Fprintf(os.Stdout, "Root node: %v\n", root)
	}
	return 0
}

func runSpec(args []string) int {
	home, err := paths.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch args[0] {
	case "path":
		fmt.Fprintln(os.Stdout, cli.SpecPath(home, cli.SpecVersion))
		return 0
	case "show":
		topic := "authoring"
		if len(args) > 1 {
			topic = args[1]
		}
		data, err := cli.SpecShow(home, topic)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Fprintln(os.Stdout, string(data))
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: flows spec {path|show [authoring|authoring-v2|protocol|workflow|workflow-v2|tool]}")
		return 2
	}
}

func service(action string) error {
	home, err := paths.Resolve()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var start client.Starter
	if action == "status" {
		start = client.StartInstalled
	}
	c, err := client.Connect(ctx, home, start)
	if err != nil {
		return err
	}
	defer c.Close()
	if action == "shutdown" {
		return c.Shutdown(ctx)
	}
	health, err := c.Health(ctx)
	if err == nil {
		fmt.Fprintln(os.Stdout, health.Status)
	}
	return err
}
