package library

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/romanvolkov/flows/internal/paths"
)

func actionSDKReference(home paths.Home, id, digest string) string {
	return filepath.Join(home.State, "action-sdk-refs", id, digest)
}

// StoreActionSDK retains an imported SDK before the workflow is published.
func StoreActionSDK(home paths.Home, source string) (string, error) {
	files, digest, err := collectPackageFiles(source)
	if err != nil {
		return "", err
	}
	base := filepath.Join(home.State, "action-sdks")
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	target := filepath.Join(base, digest)
	if _, err := os.Stat(target); err == nil {
		return digest, nil
	}
	stage, err := os.MkdirTemp(base, ".staging-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	if err := copyFileMap(source, stage, files); err != nil {
		return "", err
	}
	if err := os.Rename(stage, target); err != nil {
		if _, statErr := os.Stat(target); statErr != nil {
			return "", err
		}
	}
	return digest, nil
}

// BindActionSDK associates the retained SDK with a workflow source revision.
func BindActionSDK(home paths.Home, source, digest string) error {
	entry, err := Preview(home, source)
	if err != nil {
		return err
	}
	ref := actionSDKReference(home, entry.ID, entry.Digest)
	dir := filepath.Dir(ref)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	stage, err := os.CreateTemp(dir, ".staging-")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, writeErr := stage.WriteString(digest)
	if err := errors.Join(writeErr, stage.Close()); err != nil {
		return err
	}
	return os.Rename(stage.Name(), ref)
}

func ActionSDKPath(home paths.Home, owner IndexEntry) (string, error) {
	raw, err := os.ReadFile(actionSDKReference(home, owner.ID, owner.Digest))
	if errors.Is(err, os.ErrNotExist) {
		return home.SDKPath(), nil
	}
	if err != nil {
		return "", err
	}
	digest := string(raw)
	if value, err := hex.DecodeString(digest); err != nil || len(value) != 32 {
		return "", fmt.Errorf("invalid action SDK reference for %s", owner.ID)
	}
	dir := filepath.Join(home.State, "action-sdks", digest)
	if _, actual, err := collectPackageFiles(dir); err != nil || actual != digest {
		return "", fmt.Errorf("retained action SDK for %s is missing or changed", owner.ID)
	}
	return dir, nil
}

func ActionSDKFingerprint(home paths.Home) string {
	_, installed, _ := collectPackageFiles(home.SDKPath())
	_, references, _ := collectPackageFiles(filepath.Join(home.State, "action-sdk-refs"))
	return installed + ":" + references
}
