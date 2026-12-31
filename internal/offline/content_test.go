package offline

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/offline/bundle"
)

func archive(t *testing.T, entries map[string][]byte, compress bool) *os.File {
	t.Helper()
	f, e := os.CreateTemp(t.TempDir(), "sample")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { f.Close() })
	var dst io.Writer = f
	var gz *gzip.Writer
	if compress {
		gz = gzip.NewWriter(f)
		dst = gz
	}
	tw := tar.NewWriter(dst)
	for name, raw := range entries {
		if e = tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(raw)), Mode: 0644}); e != nil {
			t.Fatal(e)
		}
		if _, e = tw.Write(raw); e != nil {
			t.Fatal(e)
		}
	}
	if e = tw.Close(); e != nil {
		t.Fatal(e)
	}
	if compress && gz.Close() != nil {
		t.Fatal("gzip")
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		t.Fatal(e)
	}
	return f
}

func TestImageManifestAndBlobs(t *testing.T) {
	entries := map[string][]byte{"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`)}
	put := func(data []byte) descriptor {
		hash := bundle.Hash(data)
		entries["blobs/sha256/"+hash] = data
		return descriptor{"sha256:" + hash, int64(len(data))}
	}
	config := put([]byte(`{"os":"linux","architecture":"amd64"}`))
	layer := put([]byte("fixture layer"))
	manifest := put(payload(t, map[string]any{"config": config, "layers": []descriptor{layer}}))
	entries["index.json"] = payload(t, map[string]any{"manifests": []descriptor{manifest}})
	if !checkImage(archive(t, entries, false), manifest.Digest, "amd64") {
		t.Fatal("missing image")
	}
	if checkImage(archive(t, entries, false), manifest.Digest, "arm64") {
		t.Fatal("wrong architecture")
	}
	if checkImage(archive(t, entries, false), config.Digest, "amd64") {
		t.Fatal("digest mismatch")
	}
	entries["blobs/sha256/"+strings.TrimPrefix(layer.Digest, "sha256:")] = []byte("damaged layer")
	if checkImage(archive(t, entries, false), manifest.Digest, "amd64") {
		t.Fatal("unverified layer")
	}
}

func TestSensitiveOrRestrictedContent(t *testing.T) {
	if !checkDist(archive(t, map[string][]byte{"index.html": []byte("public"), ".vite/manifest.json": []byte("{}"), ".well-known/security.txt": []byte("ok")}, true)) {
		t.Fatal("valid dist")
	}
	for _, entry := range []string{"dist/.env", ".hidden/config", ".well-known/.env", ".vite/sub/.git/config", "../etc/passwd", "data/local.sqlite", "boot/DMJdbcDriver18.jar", "key.pem", "access.log"} {
		if checkDist(archive(t, map[string][]byte{entry: []byte("private")}, true)) {
			t.Fatal(entry)
		}
	}
	for _, entry := range []string{"BOOT-INF/lib/DmJdbcDriver.jar", "config/application.yml"} {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, e := zw.Create(entry)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = io.WriteString(w, "password: private"); e != nil {
			t.Fatal(e)
		}
		if e = zw.Close(); e != nil {
			t.Fatal(e)
		}
		src, e := os.CreateTemp(t.TempDir(), "fixture")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = src.Write(buf.Bytes()); e != nil {
			t.Fatal(e)
		}
		if checkJar(src, int64(buf.Len())) {
			t.Fatal("unsafe jar")
		}
		src.Close()
	}
}
