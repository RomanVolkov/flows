package exchange

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/romanvolkov/flows/internal/command"
	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/workflow"
	"golang.org/x/mod/semver"
)

const (
	MaxBundleEntries           = 4096
	MaxBundleUncompressedBytes = 64 << 20
)

var (
	ErrMalformedBundle  = errors.New("malformed .flows bundle")
	ErrDigestMismatch   = errors.New("bundle payload checksum mismatch")
	ErrBundleLimit      = errors.New("bundle exceeds entry or size limit")
	ErrUnsafeBundlePath = errors.New("unsafe path or symlink in bundle")
)

// BundlePreview is the shared CLI/app preview of a .flows ZIP or unpacked directory.
type BundlePreview struct {
	SourcePath       string               `json:"source_path"`
	Manifest         BundleManifest       `json:"manifest"`
	Status           library.ImportStatus `json:"status"`
	BuildRequired    bool                 `json:"build_required"`
	EngineCompatible bool                 `json:"engine_compatible"`
	CredentialGaps   []string             `json:"credential_gaps,omitempty"`
	executables      map[string]bool
	payloads         map[string][]byte
}

// PreviewBundle parses and verifies a .flows ZIP or unpacked manifest directory
// without writing to home or executing any build.
func PreviewBundle(home paths.Home, sourcePath string) (BundlePreview, error) {
	info, err := os.Stat(sourcePath)
	if err != nil {
		return BundlePreview{}, err
	}

	executables := map[string]bool{}
	var payloads map[string][]byte
	if info.IsDir() {
		payloads, err = readUnpackedBundle(sourcePath, executables)
	} else {
		payloads, err = readZipBundle(sourcePath, executables)
	}
	if err != nil {
		return BundlePreview{}, err
	}

	rawManifest, ok := payloads["bundle.json"]
	if !ok {
		return BundlePreview{}, fmt.Errorf("%w: missing bundle.json", ErrMalformedBundle)
	}
	var manifest BundleManifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		return BundlePreview{}, fmt.Errorf("%w: invalid bundle.json: %v", ErrMalformedBundle, err)
	}
	if manifest.Schema != BundleSchemaVersion || manifest.EntryID == "" {
		return BundlePreview{}, fmt.Errorf("%w: unsupported bundle schema %q", ErrMalformedBundle, manifest.Schema)
	}

	// Verify all payload checksums before any build.
	for path, expected := range manifest.PayloadChecksums {
		data, exists := payloads[path]
		if !exists {
			return BundlePreview{}, fmt.Errorf("%w: missing payload %s", ErrDigestMismatch, path)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != expected {
			return BundlePreview{}, fmt.Errorf("%w: checksum mismatch for %s", ErrDigestMismatch, path)
		}
	}

	status := library.StatusNew
	if len(manifest.PayloadChecksums) != len(payloads)-1 {
		return BundlePreview{}, fmt.Errorf("%w: incomplete payload index", ErrMalformedBundle)
	}
	files := make(map[string]archiveEntry, len(payloads))
	for path, data := range payloads {
		if path != "bundle.json" {
			if _, ok := manifest.PayloadChecksums[path]; !ok {
				return BundlePreview{}, ErrDigestMismatch
			}
			files[path] = archiveEntry{data: data}
		}
	}
	foundEntry := false
	seen := map[string]bool{}
	for _, pkg := range manifest.Packages {
		if !filepath.IsLocal(pkg.ID) || filepath.Base(pkg.ID) != pkg.ID || pkg.ID == "." {
			return BundlePreview{}, ErrUnsafeBundlePath
		}
		if pkg.Kind != "workflow" && pkg.Kind != "tool" && pkg.Kind != "candidate" {
			return BundlePreview{}, ErrMalformedBundle
		}
		if pkg.Path != "packages/"+pkg.Kind+"s/"+pkg.ID || seen[pkg.Path] {
			return BundlePreview{}, ErrMalformedBundle
		}
		seen[pkg.Path] = true
		if pkg.Digest != dirDigest(files, pkg.Path) {
			return BundlePreview{}, ErrDigestMismatch
		}
		if pkg.Kind == "candidate" {
			continue
		}
		if _, ok := payloads[pkg.Path+"/"+pkg.Kind+".yaml"]; !ok {
			return BundlePreview{}, ErrMalformedBundle
		}
		root := home.Workflows()
		if pkg.Kind == "tool" {
			root = home.Tools()
		}
		entry := pkg.ID == manifest.EntryID && pkg.Kind == manifest.EntryKind
		foundEntry = foundEntry || entry
		target := filepath.Join(root, pkg.ID)
		if _, err := os.Stat(target); os.IsNotExist(err) {
			continue
		}
		previous, err := library.Preview(home, target)
		var names []string
		prefix := pkg.Path + "/"
		for name := range files {
			if strings.HasPrefix(name, prefix) {
				names = append(names, strings.TrimPrefix(name, prefix))
			}
		}
		slices.Sort(names)
		h := sha256.New()
		for _, name := range names {
			h.Write([]byte(name + "\x00"))
			h.Write(payloads[prefix+name])
			h.Write([]byte{0})
		}
		if err != nil || previous.Digest != hex.EncodeToString(h.Sum(nil)) {
			status = library.StatusConflict
		} else if entry && status != library.StatusConflict {
			status = library.StatusIdentical
		}
	}
	if !foundEntry {
		return BundlePreview{}, ErrMalformedBundle
	}

	buildRequired := false
	for _, p := range manifest.Packages {
		if p.Kind == "tool" {
			buildRequired = true
			break
		}
	}
	if !buildRequired {
		for path, content := range payloads {
			if strings.HasPrefix(path, "packages/workflows/") && (strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
				def, _ := workflow.ParseBytes(path, content)
				if def != nil && def.Schema == "flows/v2" && def.Actions != nil {
					buildRequired = true
					break
				}
			}
		}
	}

	return BundlePreview{
		SourcePath:       sourcePath,
		Manifest:         manifest,
		Status:           status,
		BuildRequired:    buildRequired,
		EngineCompatible: engineCompatible(command.Version, manifest.EngineCompatibility),
		CredentialGaps:   manifest.ExternalPrerequisites.ProviderAccounts,
		payloads:         payloads, executables: executables,
	}, nil
}

func readZipBundle(zipPath string, executables map[string]bool) (map[string][]byte, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedBundle, err)
	}
	defer r.Close()

	if len(r.File) > MaxBundleEntries {
		return nil, fmt.Errorf("%w: %d entries", ErrBundleLimit, len(r.File))
	}

	out := make(map[string][]byte, len(r.File))
	var totalBytes int64
	for _, f := range r.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: symlink %s", ErrUnsafeBundlePath, f.Name)
		}
		clean := filepath.ToSlash(filepath.Clean(f.Name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("%w: %s", ErrUnsafeBundlePath, f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		limited := io.LimitReader(rc, MaxBundleUncompressedBytes-totalBytes+1)
		data, err := io.ReadAll(limited)
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
		totalBytes += int64(len(data))
		if totalBytes > MaxBundleUncompressedBytes {
			return nil, fmt.Errorf("%w: uncompressed size exceeds limit", ErrBundleLimit)
		}
		if _, exists := out[clean]; exists {
			return nil, ErrMalformedBundle
		}
		executables[clean] = f.Mode().Perm()&0111 != 0
		out[clean] = data
	}
	return out, nil
}

func readUnpackedBundle(dir string, executables map[string]bool) (map[string][]byte, error) {
	out := make(map[string][]byte)
	var totalBytes int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %s", ErrUnsafeBundlePath, p)
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if len(out) >= MaxBundleEntries {
			return ErrBundleLimit
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		totalBytes += int64(len(data))
		if totalBytes > MaxBundleUncompressedBytes {
			return ErrBundleLimit
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		executables[filepath.ToSlash(rel)] = info.Mode().Perm()&0111 != 0
		out[filepath.ToSlash(rel)] = data
		return nil
	})
	return out, err
}

func engineCompatible(version, bounds string) bool {
	if version == "dev" {
		version = actionsEngineVersion
	}
	version = "v" + strings.TrimPrefix(version, "v")
	if !semver.IsValid(version) {
		return false
	}
	fields := strings.Fields(bounds)
	if len(fields) != 2 || !strings.HasPrefix(fields[0], ">=") || !strings.HasPrefix(fields[1], "<") {
		return false
	}
	minimum, maximum := "v"+fields[0][2:], "v"+fields[1][1:]
	return semver.IsValid(minimum) && semver.IsValid(maximum) &&
		semver.Compare(version, minimum) >= 0 && semver.Compare(version, maximum) < 0
}
