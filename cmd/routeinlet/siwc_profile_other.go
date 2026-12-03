//go:build !linux && !darwin

package main

import "errors"

var errSIWCPlatform = errors.New("siwc_requires_linux_or_macos")

func privateSIWCDir(string) bool               { return false }
func readSIWCFile(string) ([]byte, error)      { return nil, errSIWCPlatform }
func lockSIWCRefresh(string) (func(), error)   { return nil, errSIWCPlatform }
func writeSIWCFileAtomic(string, []byte) error { return errSIWCPlatform }
func createSIWCMarker(string) error            { return errSIWCPlatform }
func removeSIWCMarker(string) error            { return errSIWCPlatform }
