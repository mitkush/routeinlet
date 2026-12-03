//go:build !linux && !darwin

package main

import "errors"

func privateSIWCDir(string) bool          { return false }
func readSIWCFile(string) ([]byte, error) { return nil, errors.New("siwc_requires_linux_or_macos") }
