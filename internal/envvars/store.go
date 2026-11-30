// Package envvars stores daemon-wide environment variables in the macOS login
// keychain and applies them to the running daemon process.
package envvars

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const service = "dev.flows.environment"

var validName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var mu sync.Mutex

// List returns configured variable names without exposing their values.
func List(path string) ([]string, error) {
	mu.Lock()
	defer mu.Unlock()
	names, err := readNames(path)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// Save stores a variable in Keychain and makes it available to future child
// processes launched by this daemon.
func Save(path, name, value string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid environment variable name")
	}
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("environment variable values cannot contain NUL")
	}
	mu.Lock()
	defer mu.Unlock()
	if err := keychainSave(service, name, value); err != nil {
		return fmt.Errorf("save Keychain item: %w", err)
	}
	names, err := readNames(path)
	if err != nil {
		return err
	}
	if !contains(names, name) {
		names = append(names, name)
	}
	if err := writeNames(path, names); err != nil {
		return err
	}
	return os.Setenv(name, value)
}

// Delete removes a variable from Keychain and from this daemon's environment.
func Delete(path, name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid environment variable name")
	}
	mu.Lock()
	defer mu.Unlock()
	if err := keychainDelete(service, name); err != nil {
		return fmt.Errorf("delete Keychain item: %w", err)
	}
	names, err := readNames(path)
	if err != nil {
		return err
	}
	filtered := names[:0]
	for _, item := range names {
		if item != name {
			filtered = append(filtered, item)
		}
	}
	if err := writeNames(path, filtered); err != nil {
		return err
	}
	return os.Unsetenv(name)
}

// Load restores saved values into the daemon environment at startup.
func Load(path string) error {
	mu.Lock()
	defer mu.Unlock()
	names, err := readNames(path)
	if err != nil {
		return err
	}
	for _, name := range names {
		value, err := keychainGet(service, name)
		if err != nil {
			return fmt.Errorf("read Keychain item %s: %w", name, err)
		}
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}

func readNames(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return nil, fmt.Errorf("read environment variable index: %w", err)
	}
	return names, nil
}

func writeNames(path string, names []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(names)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func contains(names []string, name string) bool {
	for _, item := range names {
		if item == name {
			return true
		}
	}
	return false
}
