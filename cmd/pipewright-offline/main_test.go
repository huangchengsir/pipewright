package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/offline/bundle"
)

func TestCLIKeygenAndVerify(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "issuer.key")
	pubFile := filepath.Join(dir, "issuer.pub")
	pkg := filepath.Join(dir, "test.pwb")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"keygen", keyFile}, &out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pubFile, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if run(t.Context(), []string{"keygen", keyFile}, io.Discard) == nil {
		t.Fatal("overwrote key")
	}
	key, err := bundle.ReadKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	customer, _, _ := ed25519.GenerateKey(nil)
	m := bundle.Manifest{Format: 1, ID: "pkg", Team: "team", Project: "shop", ReceiptKey: customer, Target: bundle.Target{Arch: "amd64", Platform: "compose", Customer: "customer", Baseline: "1", Version: "2"}}
	for _, name := range []string{"deploy.json", "recovery.md", "variables.md", "LICENSE", "THIRD-PARTY", "prerequisites.md", "pipewright-offline", "apps/shop.jar"} {
		f := bundle.File{Path: name, Size: int64(len(name)), SHA256: bundle.Hash([]byte(name))}
		if f.Kind() != "" {
			f.Project = m.Project
			f.Run = "run"
			f.Artifact = "artifact"
			f.Commit = strings.Repeat("b", 40)
		}
		m.Files = append(m.Files, f)
	}
	var b bytes.Buffer
	if e := bundle.Pack(&b, m, key, func(f bundle.File) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(f.Path)), nil }); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(pkg, b.Bytes(), 0600); e != nil {
		t.Fatal(e)
	}
	out.Reset()
	args := []string{"verify", "-issuer", pubFile, pkg}
	if e := run(t.Context(), args, &out); e != nil {
		t.Fatal(e)
	}
	var got bundle.Verified
	if json.Unmarshal(out.Bytes(), &got) != nil || got.Digest != bundle.Hash(b.Bytes()) {
		t.Fatal("wrong digest")
	}
	if e := os.Truncate(pkg, int64(b.Len()-1)); e != nil {
		t.Fatal(e)
	}
	if run(t.Context(), args, io.Discard) == nil {
		t.Fatal("accepted truncated package")
	}
}

func TestStaticDistExtraction(t *testing.T) {
	for _, name := range []string{"index.html", "../escape", "/absolute", "nested/../../escape", ".env", "asset\\bad"} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			if e := tw.WriteHeader(&tar.Header{Name: name, Mode: 0777, Size: 2}); e != nil {
				t.Fatal(e)
			}
			if _, e := io.WriteString(tw, "ok"); e != nil {
				t.Fatal(e)
			}
			if tw.Close() != nil || gz.Close() != nil {
				t.Fatal("fixture")
			}
			root, e := os.OpenRoot(t.TempDir())
			if e != nil {
				t.Fatal(e)
			}
			defer root.Close()
			e = staticFiles(&buf, root)
			if name != "index.html" {
				if e == nil {
					t.Fatal("unsafe entry accepted")
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			raw, e := root.ReadFile(name)
			if e != nil || string(raw) != "ok" {
				t.Fatal(e)
			}
		})
	}
}

func TestStaticPreparationPublishesOnlyCompleteVersions(t *testing.T) {
	dir := t.TempDir()
	releases := filepath.Join(dir, "releases")
	if e := os.MkdirAll(filepath.Join(releases, "old"), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "deploy.json"), []byte(`{"variables":[]}`), 0600); e != nil {
		t.Fatal(e)
	}
	s := staticRuntime{config: bundle.StaticSite{Root: dir}, app: bundle.File{Path: "web.tar.gz"}}
	v := bundle.Verified{Manifest: bundle.Manifest{Target: bundle.Target{Version: "new"}}}
	write := func(names ...string) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for _, name := range names {
			if e := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: 2}); e != nil {
				t.Fatal(e)
			}
			if _, e := tw.Write([]byte("ok")); e != nil {
				t.Fatal(e)
			}
		}
		if tw.Close() != nil || gz.Close() != nil {
			t.Fatal("tar fixture")
		}
		if e := os.WriteFile(filepath.Join(dir, s.app.Path), buf.Bytes(), 0600); e != nil {
			t.Fatal(e)
		}
	}
	for _, bad := range []string{".env", "boot/dmjdbc.jar", "private/.secret", "access.log"} {
		write("index.html", bad)
		if s.prepare(dir, v) == nil {
			t.Fatal("accepted unsafe file", bad)
		}
		items, err := os.ReadDir(releases)
		if err != nil || len(items) != 1 || items[0].Name() != "old" {
			t.Fatal("failed prepare left version or removed old data", items, err)
		}
	}
	write("asset.js")
	if s.prepare(dir, v) == nil {
		t.Fatal("accepted missing index")
	}
	write("index.html", ".vite/manifest.json", ".well-known/security.txt")
	if e := s.prepare(dir, v); e != nil {
		t.Fatal("retry failed", e)
	}
	for _, name := range []string{"index.html", ".vite/manifest.json", ".well-known/security.txt"} {
		data, e := os.ReadFile(filepath.Join(releases, "new", name))
		if e != nil || string(data) != "ok" {
			t.Fatal(name, e)
		}
	}
	v.Version = "old"
	if s.prepare(dir, v) == nil {
		t.Fatal("overwrote unrelated empty directory")
	}
	old, e := os.ReadDir(filepath.Join(releases, "old"))
	if e != nil || len(old) > 0 {
		t.Fatal("old release changed", e)
	}
}
