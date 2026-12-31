// Package bundle defines the offline wire protocol. It deliberately has no
// database, daemon or network dependency. A PWB is a signed canonical manifest
// followed by exactly its file bytes in order, with no archive path semantics.
package bundle

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode"
)

const (
	maxManifest = 256 << 10
	maxSize     = 64 << 30
	domain      = "Pipewright/offline/1\x00"
)

var (
	ErrInvalid = errors.New("offline: invalid or untrusted package")
	identifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,95}$")
	digest     = regexp.MustCompile("^[a-f0-9]{64}$")
	commit     = regexp.MustCompile("^[a-f0-9]{40}$")
)

type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Source fields are absent on release documentation and tooling.
	Project     string   `json:"projectId,omitempty"`
	Run         string   `json:"runId,omitempty"`
	Artifact    string   `json:"artifactId,omitempty"`
	Commit      string   `json:"commit,omitempty"`
	ImageDigest string   `json:"imageDigest,omitempty"`
	Depends     []string `json:"depends,omitempty"`
}

type Target struct {
	Customer     string `json:"customer"`
	Version      string `json:"version"`
	Baseline     string `json:"baseline"`
	Arch         string `json:"arch"`
	Platform     string `json:"platform"`
	Irreversible bool   `json:"irreversible"`
	Files        []File `json:"files"`
}

type Manifest struct {
	Format     int    `json:"format"`
	ID         string `json:"id"`
	Team       string `json:"teamId"`
	Project    string `json:"projectId"`
	Batch      string `json:"batchId,omitempty"`
	ReceiptKey []byte `json:"receiptKey"`
	Target
}

func (f File) Kind() string {
	if !strings.HasPrefix(f.Path, "apps/") {
		return ""
	}
	switch {
	case strings.HasSuffix(f.Path, ".jar"):
		return "jar"
	case strings.HasSuffix(f.Path, ".tar.gz"):
		return "dist"
	case strings.HasSuffix(f.Path, ".oci.tar"):
		return "image"
	}
	return ""
}

func (m Manifest) Size() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

func (m Manifest) Validate() error {
	if m.Format != 1 || !identifier.MatchString(m.ID) || (m.Team != "__single__" && !identifier.MatchString(m.Team)) ||
		!identifier.MatchString(m.Project) || (m.Batch != "" && !identifier.MatchString(m.Batch)) ||
		len(m.ReceiptKey) != ed25519.PublicKeySize || bytes.Equal(m.ReceiptKey, make([]byte, 32)) ||
		m.Customer == "" || len(m.Customer) > 128 || strings.TrimSpace(m.Customer) != m.Customer || strings.IndexFunc(m.Customer, unicode.IsControl) >= 0 ||
		!identifier.MatchString(m.Version) || !identifier.MatchString(m.Baseline) || m.Version == m.Baseline ||
		(m.Arch != "amd64" && m.Arch != "arm64") || (m.Platform != "compose" && m.Platform != "kubernetes") ||
		len(m.Files) > 128 {
		return ErrInvalid
	}
	required := map[string]bool{"pipewright-offline": true, "recovery.md": true, "variables.md": true, "LICENSE": true, "THIRD-PARTY": true, "prerequisites.md": true, "deploy.json": true}
	seen := map[string]bool{}
	projects := map[string]bool{}
	var size int64
	migrations := false
	for _, f := range m.Files {
		if seen[f.Path] || f.Size <= 0 || f.Size > maxSize-size || !digest.MatchString(f.SHA256) {
			return ErrInvalid
		}
		size += f.Size
		if kind := f.Kind(); kind != "" {
			if !identifier.MatchString(strings.TrimPrefix(f.Path, "apps/")) || !identifier.MatchString(f.Project) || !identifier.MatchString(f.Run) ||
				!identifier.MatchString(f.Artifact) || !commit.MatchString(f.Commit) || projects[f.Project] ||
				(kind == "image" && (!strings.HasPrefix(f.ImageDigest, "sha256:") || !digest.MatchString(strings.TrimPrefix(f.ImageDigest, "sha256:")))) ||
				(kind != "image" && f.ImageDigest != "") {
				return ErrInvalid
			}
			for _, dep := range f.Depends {
				if !projects[dep] {
					return ErrInvalid
				}
			}
			projects[f.Project] = true
		} else {
			if f.Project != "" || f.Run != "" || f.Artifact != "" || f.Commit != "" || f.ImageDigest != "" || len(f.Depends) != 0 {
				return ErrInvalid
			}
			if required[f.Path] {
				delete(required, f.Path)
			} else if strings.HasPrefix(f.Path, "migrations/") && strings.HasSuffix(f.Path, ".sql") && identifier.MatchString(strings.TrimPrefix(f.Path, "migrations/")) {
				migrations = true
			} else {
				return ErrInvalid
			}
		}
		seen[f.Path] = true
	}
	if len(required) != 0 || !projects[m.Project] || (len(projects) > 1 && m.Batch == "") || (m.Irreversible && !migrations) {
		return ErrInvalid
	}
	return nil
}

func Hash(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func copyExact(w io.Writer, r io.Reader, f File) error {
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(w, h), r, f.Size); err != nil || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return ErrInvalid
	}
	return nil
}

func atEnd(r io.Reader) bool {
	var b [1]byte
	n, err := r.Read(b[:])
	return n == 0 && err == io.EOF
}

func Pack(w io.Writer, m Manifest, key ed25519.PrivateKey, open func(File) (io.ReadCloser, error)) error {
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > maxManifest || m.Validate() != nil || len(key) != ed25519.PrivateKeySize || bytes.Equal(key.Public().(ed25519.PublicKey), m.ReceiptKey) {
		return ErrInvalid
	}
	if err = binary.Write(w, binary.BigEndian, uint32(len(raw))); err != nil {
		return err
	}
	if _, err = w.Write(raw); err != nil {
		return err
	}
	if _, err = w.Write(ed25519.Sign(key, append([]byte(domain), raw...))); err != nil {
		return err
	}
	for _, f := range m.Files {
		src, e := open(f)
		if e != nil {
			return ErrInvalid
		}
		e = copyExact(w, src, f)
		ok := e == nil && atEnd(src)
		if src.Close() != nil || !ok {
			return ErrInvalid
		}
	}
	return nil
}

type Verified struct {
	Manifest
	Digest string `json:"digest"`
}

func read(r io.Reader, issuer ed25519.PublicKey, create func(File) (io.WriteCloser, error)) (Verified, error) {
	if len(issuer) != ed25519.PublicKeySize {
		return Verified{}, ErrInvalid
	}
	h := sha256.New()
	src := io.TeeReader(r, h)
	var size uint32
	if binary.Read(src, binary.BigEndian, &size) != nil || size > maxManifest {
		return Verified{}, ErrInvalid
	}
	raw, sig := make([]byte, size), make([]byte, ed25519.SignatureSize)
	if _, err := io.ReadFull(src, raw); err != nil {
		return Verified{}, ErrInvalid
	}
	if _, err := io.ReadFull(src, sig); err != nil || !ed25519.Verify(issuer, append([]byte(domain), raw...), sig) {
		return Verified{}, ErrInvalid
	}
	var m Manifest
	if json.Unmarshal(raw, &m) != nil || m.Validate() != nil || bytes.Equal(issuer, m.ReceiptKey) {
		return Verified{}, ErrInvalid
	}
	canonical, _ := json.Marshal(m)
	if !bytes.Equal(raw, canonical) {
		return Verified{}, ErrInvalid
	}
	for _, f := range m.Files {
		if create == nil {
			if err := copyExact(io.Discard, src, f); err != nil {
				return Verified{}, err
			}
			continue
		}
		dst, err := create(f)
		if err != nil {
			return Verified{}, err
		}
		err = copyExact(dst, src, f)
		if dst.Close() != nil || err != nil {
			return Verified{}, ErrInvalid
		}
	}
	if !atEnd(src) {
		return Verified{}, ErrInvalid
	}
	return Verified{Manifest: m, Digest: hex.EncodeToString(h.Sum(nil))}, nil
}

func Verify(r io.Reader, issuer ed25519.PublicKey) (Verified, error) { return read(r, issuer, nil) }
