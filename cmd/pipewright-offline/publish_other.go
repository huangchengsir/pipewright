//go:build !linux

package main

import "os"

// Non-Linux builds only run archive validation and isolated filesystem tests.
func publishDirectory(src, dst string) error {
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		return os.ErrExist
	}
	return os.Rename(src, dst)
}
