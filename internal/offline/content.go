package offline

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/huangchengsir/pipewright/internal/offline/bundle"
)

var (
	variableName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	secretMarker = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY-----|(?:password|passwd|secret|token|api[_-]?key)["']?\s*[:=]\s*["']?[[:alnum:]]`)
)

func scanText(r io.Reader) bool {
	raw, e := io.ReadAll(io.LimitReader(r, (8<<20)+1))
	return e == nil && len(raw) <= 8<<20 && utf8.Valid(raw) && !bytes.ContainsRune(raw, 0) && !secretMarker.Match(raw)
}

func checkJar(src *os.File, size int64) bool {
	z, e := zip.NewReader(src, size)
	if e != nil || len(z.File) == 0 || len(z.File) > 100000 {
		return false
	}
	seen := map[string]bool{}
	for _, f := range z.File {
		if !bundle.SafeArchivePath(strings.TrimSuffix(f.Name, "/")) || seen[f.Name] || (!f.Mode().IsRegular() && !f.Mode().IsDir()) {
			return false
		}
		seen[f.Name] = true
		switch strings.ToLower(path.Ext(f.Name)) {
		case ".xml", ".properties", ".yaml", ".yml", ".json", ".conf":
			r, e := f.Open()
			if e != nil {
				return false
			}
			ok := scanText(r)
			r.Close()
			if !ok {
				return false
			}
		}
	}
	return true
}

func checkDist(src *os.File) bool {
	gz, e := gzip.NewReader(src)
	if e != nil {
		return false
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	var total int64
	for len(seen) < 100000 {
		h, e := tr.Next()
		if e == io.EOF {
			var tail [1]byte
			n, e := gz.Read(tail[:])
			return total > 0 && n == 0 && e == io.EOF
		}
		if e != nil {
			return false
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !bundle.SafeDistPath(name, h.Typeflag == tar.TypeDir) || seen[name] || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir) || h.Size > 8<<30-total {
			return false
		}
		seen[name] = true
		total += h.Size
		if h.Typeflag == tar.TypeReg && strings.HasSuffix(h.Name, ".json") && !scanText(tr) {
			return false
		}
	}
	return false
}

type descriptor struct {
	Digest string
	Size   int64
}

// Accept one self-contained OCI image layout. The registry digest identifies
// its manifest, while the delivery file hash identifies the full archive.
func checkImage(src *os.File, imageDigest, arch string) bool {
	tr := tar.NewReader(src)
	type blob struct{ offset, size int64 }
	blobs := map[string]blob{}
	var index struct{ Manifests []descriptor }
	layout := false
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return false
		}
		if h.Typeflag == tar.TypeDir && (h.Name == "blobs/" || h.Name == "blobs/sha256/") {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size <= 0 {
			return false
		}
		switch h.Name {
		case "oci-layout":
			var l struct{ ImageLayoutVersion string }
			if layout || h.Size > 1024 || json.NewDecoder(tr).Decode(&l) != nil || l.ImageLayoutVersion != "1.0.0" {
				return false
			}
			layout = true
		case "index.json":
			if len(index.Manifests) != 0 || h.Size > 1<<20 || json.NewDecoder(tr).Decode(&index) != nil || len(index.Manifests) != 1 || index.Manifests[0].Digest != imageDigest {
				return false
			}
		default:
			if !strings.HasPrefix(h.Name, "blobs/sha256/") || len(blobs) >= 512 {
				return false
			}
			offset, e := src.Seek(0, io.SeekCurrent)
			if e != nil {
				return false
			}
			sum := sha256.New()
			if _, e = io.Copy(sum, tr); e != nil {
				return false
			}
			hexsum := hex.EncodeToString(sum.Sum(nil))
			if h.Name != "blobs/sha256/"+hexsum || blobs["sha256:"+hexsum].size != 0 {
				return false
			}
			blobs["sha256:"+hexsum] = blob{offset, h.Size}
		}
	}
	if !layout || len(index.Manifests) != 1 {
		return false
	}
	// Some producers pad a tar to the next record boundary.
	padding, e := io.ReadAll(io.LimitReader(src, 65537))
	if e != nil || len(padding) > 65536 || len(bytes.Trim(padding, "\x00")) != 0 {
		return false
	}
	take := func(d descriptor, out any) bool {
		b, ok := blobs[d.Digest]
		if !ok || b.size != d.Size {
			return false
		}
		delete(blobs, d.Digest)
		if out == nil {
			return true
		}
		if b.size > 4<<20 {
			return false
		}
		raw, e := io.ReadAll(io.NewSectionReader(src, b.offset, b.size))
		return e == nil && json.Unmarshal(raw, out) == nil && !secretMarker.Match(raw)
	}
	var m struct {
		Config descriptor
		Layers []descriptor
	}
	var cfg struct{ Architecture, OS string }
	if !take(index.Manifests[0], &m) || !take(m.Config, &cfg) || cfg.Architecture != arch || cfg.OS != "linux" || len(m.Layers) == 0 {
		return false
	}
	for _, layer := range m.Layers {
		if !take(layer, nil) {
			return false
		}
	}
	return len(blobs) == 0
}

// Local checks complement the operator's full, digest-specific review. Never
// treat heuristic checks as clearance for nested content or redistribution.
func checkContent(src *os.File, f bundle.File, m bundle.Manifest) bool {
	info, e := src.Stat()
	if e != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
		return false
	}
	switch f.Kind() {
	case "image":
		return checkImage(src, f.ImageDigest, m.Arch)
	case "jar":
		return checkJar(src, f.Size)
	case "dist":
		return checkDist(src)
	}
	switch f.Path {
	case "deploy.json":
		if f.Size > 1<<20 {
			return false
		}
		var template struct {
			Platform  string   `json:"platform"`
			Variables []string `json:"variables"`
		}
		raw, e := io.ReadAll(io.LimitReader(src, f.Size+1))
		if e != nil || decode(raw, &template) != nil || template.Platform != m.Platform {
			return false
		}
		for _, name := range template.Variables {
			if !variableName.MatchString(name) {
				return false
			}
		}
		return true
	case "pipewright-offline":
		var header [20]byte
		_, e := io.ReadFull(src, header[:])
		return e == nil && string(header[:6]) == "\x7fELF\x02\x01" && header[19] == 0 && ((m.Arch == "arm64" && header[18] == 183) || (m.Arch == "amd64" && header[18] == 62))
	default:
		return scanText(src)
	}
}
