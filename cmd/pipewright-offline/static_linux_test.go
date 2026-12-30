package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPublicAssetsWithPrivateInstallerUmask(t *testing.T) {
	// No parallel tests while the process umask is set.
	state := t.TempDir()
	root := filepath.Join(state, "private-stage")
	old := unix.Umask(0077)
	defer unix.Umask(old)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"index.html", "js/sub/app.js"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0700, Size: 2}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
	}
	if tw.Close() != nil || gz.Close() != nil {
		t.Fatal("fixture")
	}
	if _, err := extractStatic(&buf, root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "receipt"), []byte("ok"), 0666); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"receipt": 0600, "private-stage": 0700,
		"private-stage/index.html": 0644, "private-stage/js": 0755,
		"private-stage/js/sub": 0755, "private-stage/js/sub/app.js": 0644} {
		fi, err := os.Stat(filepath.Join(state, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %o, want %o", name, fi.Mode().Perm(), want)
		}
	}
}
