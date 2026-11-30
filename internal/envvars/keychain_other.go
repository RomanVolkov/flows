//go:build !darwin || !cgo

package envvars

import "errors"

var errUnavailable = errors.New("macOS Keychain is unavailable")

func keychainSave(string, string, string) error  { return errUnavailable }
func keychainGet(string, string) (string, error) { return "", errUnavailable }
func keychainDelete(string, string) error        { return errUnavailable }
