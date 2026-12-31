package agentwire

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if os.Mkdir(filepath.Join(dir, ".git"), 0700) != nil || os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("must stay local"), 0600) != nil || os.WriteFile(filepath.Join(dir, "source"), []byte("build me"), 0600) != nil {
		t.Fatal("seed")
	}
	a, err := Pack(t.Context(), dir)
	if err != nil || bytes.Contains(a.Bytes, []byte("must stay local")) {
		t.Fatal("Git metadata")
	}
	if err = a.Extract(t.Context(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	a.Bytes[0] ^= 1
	if a.Extract(t.Context(), t.TempDir()) == nil {
		t.Fatal("digest mismatch")
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, path := range []string{"./", "./dist/", "./dist/file"} {
		h := tar.Header{Name: path, Typeflag: tar.TypeDir, Mode: 0755}
		if path == "./dist/file" {
			h.Typeflag = tar.TypeReg
			h.Size = 1
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size == 1 {
			_, _ = tw.Write([]byte("x"))
		}
	}
	_ = tw.Close()
	b.Write(make([]byte, 4096))
	output := Archive{Bytes: b.Bytes(), SHA256: Digest(b.Bytes())}
	if err = output.Replace(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if file, err := os.ReadFile(filepath.Join(dir, "dist", "file")); err != nil || string(file) != "x" {
		t.Fatal("return workspace")
	}
}
func TestInvalidArchiveAndLimits(t *testing.T) {
	for _, name := range []string{"../bad", "/bad", `..\bad`, ".git/x", "a/../../bad", "x:ads", "symlink"} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		h := tar.Header{Name: name, Typeflag: tar.TypeReg}
		if name == "symlink" {
			h.Typeflag = tar.TypeSymlink
			h.Linkname = "../bad"
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		_ = tw.Close()
		a := Archive{Bytes: b.Bytes(), SHA256: Digest(b.Bytes())}
		if a.Extract(t.Context(), t.TempDir()) == nil {
			t.Fatal("accepted invalid entry")
		}
	}
	for _, test := range []struct{ image, work, cpu, mem string }{
		{"-flag", "/workspace", "", ""}, {"good", "/workspace/../etc", "", ""}, {"good", "/workspace", "NaN", ""}, {"good", "/workspace", "2.01", ""}, {"good", "/workspace", "", "4096m"},
	} {
		job := Job{Image: test.image, Command: []string{"sh", "-c", "true"}, Workdir: test.work, CPU: test.cpu, Memory: test.mem}
		if job.Validate() == nil {
			t.Fatal("accepted unsafe job")
		}
	}
}
