//go:build !darwin

package runner

import "errors"

func cloneFile(string, string) error { return errors.New("clonefile is macOS only") }
