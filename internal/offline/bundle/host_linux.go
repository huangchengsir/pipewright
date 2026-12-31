package bundle

import (
	"os"

	"golang.org/x/sys/unix"
)

func lock(dir string) (func(), error) {
	f, e := os.Open(dir)
	if e != nil {
		return nil, e
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		f.Close()
		return nil, ErrReconcile
	}
	return func() { f.Close() }, nil
}
func syncDir(dir string) error {
	f, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func space(dir string, n int64) error {
	var stat unix.Statfs_t
	info, e := os.Lstat(dir)
	if e != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || unix.Statfs(dir, &stat) != nil ||
		stat.Bsize <= 0 || uint64(stat.Bavail) < (uint64(n)+uint64(stat.Bsize)-1)/uint64(stat.Bsize) {
		return ErrPreflight
	}
	return nil
}
