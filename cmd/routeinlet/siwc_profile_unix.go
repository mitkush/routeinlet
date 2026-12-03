//go:build linux || darwin

package main

import (
	"errors"
	"io"
	"os"
	"syscall"
)

func privateSIWCDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Getuid())
}

func readSIWCFile(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("private_profile_required")
	}
	f := os.NewFile(uintptr(fd), "credential")
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, errors.New("private_profile_required")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private_profile_required")
	}
	b, err := io.ReadAll(io.LimitReader(f, siwcLimit+1))
	if err != nil || len(b) > siwcLimit {
		return nil, errors.New("credential_invalid")
	}
	return b, nil
}
