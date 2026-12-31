package main

import "golang.org/x/sys/unix"

// Never replace even an empty directory created after the preflight check.
func publishDirectory(src, dst string) error {
	return unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
}
