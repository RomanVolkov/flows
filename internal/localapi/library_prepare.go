package localapi

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/romanvolkov/flows/internal/catalog"
	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/plugin"
	"github.com/romanvolkov/flows/internal/workflow"
)

type preparedTool struct {
	entry  library.IndexEntry
	active plugin.ActiveTool
	pkg    catalog.PackageProvenance
	err    error
}

type libraryReconciler struct {
	home paths.Home
	wake chan struct{}

	mu       sync.RWMutex
	index    library.IndexSnapshot
	prepared map[string]*workflow.LaunchSnapshot
	tools    map[string]preparedTool
	lastScan *library.IndexSnapshot
	lastSDK  string

	prepareTool func(context.Context, library.IndexEntry) preparedTool
}

func newLibraryReconciler(home paths.Home) *libraryReconciler {
	w := &libraryReconciler{
		home:  home,
		wake:  make(chan struct{}, 1),
		index: library.IndexSnapshot{Entries: []library.IndexEntry{}},
		tools: make(map[string]preparedTool),
	}
	w.prepareTool = w.buildTool
	w.trigger()
	return w
}

func (w *libraryReconciler) trigger() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// syncFromDisk performs a fast disk scan so deleted workflows/tools disappear
// immediately from /v1/workflows and /v1/library, and newly added or edited
// packages immediately report status "preparing" while background reconcile runs.
func (w *libraryReconciler) syncFromDisk() {
	scan, err := library.Scan(w.home, nil)
	if err != nil {
		return
	}
	sdkDigest := library.ActionSDKFingerprint(w.home)

	w.mu.Lock()
	defer w.mu.Unlock()

	if reflect.DeepEqual(w.lastScan, scan) && w.lastSDK == sdkDigest {
		return
	}

	diskEntries := make(map[string]library.IndexEntry, len(scan.Entries))
	for _, e := range scan.Entries {
		diskEntries[string(e.Kind)+":"+e.ID] = e
	}
	existingByKey := make(map[string]library.IndexEntry, len(w.index.Entries))
	for _, e := range w.index.Entries {
		existingByKey[string(e.Kind)+":"+e.ID] = e
	}

	updated := *scan
	updated.Entries = make([]library.IndexEntry, len(scan.Entries))
	for i, e := range scan.Entries {
		key := string(e.Kind) + ":" + e.ID
		if prev, ok := existingByKey[key]; ok &&
			prev.Digest == e.Digest && prev.Path == e.Path && prev.Origin == e.Origin &&
			prev.Status != "" && prev.Status != "preparing" {
			e.Status = prev.Status
			e.Diagnostics = prev.Diagnostics
		} else {
			e.Status = "preparing"
		}
		updated.Entries[i] = e
	}

	if w.prepared != nil {
		for id := range w.prepared {
			if entry, ok := diskEntries[string(library.KindWorkflow)+":"+id]; !ok ||
				existingByKey[string(library.KindWorkflow)+":"+id].Digest != entry.Digest {
				delete(w.prepared, id)
			}
		}
	}
	for id, tool := range w.tools {
		if entry, ok := diskEntries[string(library.KindTool)+":"+id]; !ok ||
			tool.entry.Digest != entry.Digest || tool.entry.Path != entry.Path {
			delete(w.tools, id)
		}
	}
	w.index = updated
	w.trigger()
}

func (w *libraryReconciler) snapshot() library.IndexSnapshot {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.index
}

func (w *libraryReconciler) run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-w.wake:
		}
		w.reconcile(ctx)
	}
}

func (w *libraryReconciler) reconcile(ctx context.Context) {
	scan, err := library.Scan(w.home, nil)
	sdkDigest := library.ActionSDKFingerprint(w.home)
	w.mu.RLock()
	unchanged := reflect.DeepEqual(w.lastScan, scan) && w.lastSDK == sdkDigest
	prevTools := make(map[string]preparedTool, len(w.tools))
	for k, v := range w.tools {
		prevTools[k] = v
	}
	w.mu.RUnlock()
	if err != nil || unchanged || ctx.Err() != nil {
		return
	}
	pending := *scan
	pending.Entries = append([]library.IndexEntry{}, scan.Entries...)
	for i := range pending.Entries {
		pending.Entries[i].Status = "preparing"
	}
	w.mu.Lock()
	previous := w.index
	w.index = pending
	w.mu.Unlock()

	final := *scan
	final.Entries = append([]library.IndexEntry{}, scan.Entries...)
	reg := catalog.NewRegistry()
	_ = reg.RegisterBuiltins()
	tools := make(map[string]preparedTool)
	workflows := make(map[string]library.IndexEntry)
	for i := range final.Entries {
		entry := &final.Entries[i]
		if entry.Kind == library.KindWorkflow {
			workflows[entry.ID] = *entry
			continue
		}
		result, ok := prevTools[entry.ID]
		if !ok || result.entry.Digest != entry.Digest || result.entry.Path != entry.Path {
			result = w.prepareTool(ctx, *entry)
		}
		if result.err == nil {
			result.err = reg.RegisterPackage(result.pkg)
		}
		tools[entry.ID] = result
		setPreparation(entry, "tool_prepare_failed", result.err)
	}
	prepared := make(map[string]*workflow.LaunchSnapshot)
	privateBuilds := make(map[string]plugin.BuildReceipt)
	for i := range final.Entries {
		entry := &final.Entries[i]
		if entry.Kind != library.KindWorkflow {
			continue
		}
		def, diags := workflow.ParseFile(filepath.Join(entry.Path, "workflow.yaml"))
		loader := libraryWorkflowLoader(workflows)
		if len(diags) > 0 {
			entry.Status, entry.Diagnostics = "invalid", diags
			continue
		}
		compiled, diags := workflow.CompileWithLoader(def, reg, loader)
		if len(diags) > 0 {
			entry.Status, entry.Diagnostics = "invalid", diags
			continue
		}
		snapshot, err := workflow.CreateSnapshotWithLoader(entry.Path, compiled, reg, loader)
		if err == nil {
			err = pinWorkflowTools(ctx, snapshot, reg, tools, w, *entry, workflows, privateBuilds)
		}
		setPreparation(entry, "workflow_prepare_failed", err)
		if err == nil {
			prepared[entry.ID] = snapshot
		}
	}

	current, err := library.Scan(w.home, nil)
	if err != nil || !reflect.DeepEqual(scan, current) || sdkDigest != library.ActionSDKFingerprint(w.home) {
		restored := previous
		if err == nil && current != nil {
			present := make(map[string]bool, len(current.Entries))
			for _, e := range current.Entries {
				present[string(e.Kind)+":"+e.ID] = true
			}
			kept := make([]library.IndexEntry, 0, len(previous.Entries))
			for _, e := range previous.Entries {
				if present[string(e.Kind)+":"+e.ID] {
					kept = append(kept, e)
				}
			}
			restored.Entries = kept
		}
		w.mu.Lock()
		w.index = restored
		w.mu.Unlock()
		w.trigger()
		return
	}
	if ctx.Err() != nil {
		return
	}
	w.mu.Lock()
	w.index, w.prepared, w.tools = final, prepared, tools
	w.lastScan, w.lastSDK = scan, sdkDigest
	w.mu.Unlock()
}

func setPreparation(entry *library.IndexEntry, code string, err error) {
	entry.Status = "ready"
	if err != nil {
		entry.Status = "invalid"
		entry.Diagnostics = []workflow.Diagnostic{{File: entry.Path, Code: code, Message: err.Error(), Severity: "error"}}
	}
}

func libraryWorkflowLoader(entries map[string]library.IndexEntry) workflow.RelativeWorkflowLoader {
	return func(parent *workflow.Definition, ref string) (*workflow.Definition, error) {
		path := ""
		if entry, ok := entries[ref]; ok {
			path = filepath.Join(entry.Path, "workflow.yaml")
		} else {
			if !filepath.IsLocal(ref) {
				return nil, fmt.Errorf("invalid workflow reference %q", ref)
			}
			path = filepath.Join(filepath.Dir(parent.File), ref)
			if filepath.Ext(path) == "" {
				path = filepath.Join(path, "workflow.yaml")
			}
		}
		def, diags := workflow.ParseFile(path)
		if len(diags) > 0 {
			return nil, diags[0]
		}
		return def, nil
	}
}

func (w *libraryReconciler) buildTool(ctx context.Context, entry library.IndexEntry) (result preparedTool) {
	result.entry = entry
	pkg, err := library.ParseToolManifest(entry.Path, entry.Origin, entry.Digest, true)
	if err != nil {
		result.err = err
		return
	}
	result.pkg = pkg
	hasPlugin := false
	for _, op := range pkg.Operations {
		hasPlugin = hasPlugin || op.ExecutionKind == catalog.ExecPlugin
	}
	if !hasPlugin {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	active, err := plugin.LoadActiveTool(w.home, entry.ID)
	if err != nil || active.PackageDigest != entry.Digest {
		active, err = w.activateTool(ctx, entry)
	}
	if err == nil {
		manifestOps := make(map[string]bool)
		manifest, describeErr := plugin.Describe(ctx, active.Receipt.BinaryPath)
		err = describeErr
		if err == nil {
			for _, op := range manifest.Operations {
				manifestOps[op.ID] = true
			}
			for _, op := range pkg.Operations {
				if op.ExecutionKind == catalog.ExecPlugin && !manifestOps[op.ID] {
					err = fmt.Errorf("tool executable does not provide %q", op.ID)
					break
				}
			}
		}
	}
	result.active, result.err = active, err
	return
}

func (w *libraryReconciler) activateTool(ctx context.Context, entry library.IndexEntry) (plugin.ActiveTool, error) {
	binary := filepath.Join(entry.Path, entry.ID+"-plugin")
	if info, err := os.Stat(binary); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0100 != 0 {
		err := plugin.ActivatePrebuilt(ctx, w.home, entry.ID, entry.Version, entry.Path, binary, entry.Digest)
		if err != nil {
			return plugin.ActiveTool{}, err
		}
		return plugin.LoadActiveTool(w.home, entry.ID)
	}
	hasSource := false
	err := filepath.WalkDir(entry.Path, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (d.Name() == "go.mod" || strings.HasSuffix(d.Name(), ".go")) {
			hasSource = true
			return fs.SkipAll
		}
		return err
	})
	if err != nil {
		return plugin.ActiveTool{}, err
	}
	if !hasSource {
		return plugin.ActiveTool{}, fmt.Errorf("tool %q declares plugin operations but has no Go source or executable", entry.ID)
	}
	return plugin.Install(ctx, w.home, entry.ID, entry.Version, entry.Path, plugin.InstallOptions{PackageDigest: entry.Digest})
}
