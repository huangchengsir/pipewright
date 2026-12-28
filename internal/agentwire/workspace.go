package agentwire

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const maxEntries = 20000

func safeName(name string) bool {
	if !fs.ValidPath(name) || name == "." || len(name) > 1024 || strings.ContainsAny(name, "\\:\x00") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.EqualFold(part, ".git") || strings.TrimRight(part, " .") != part {
			return false
		}
	}
	return true
}

// Pack only regular, bounded content. The controller retains Git metadata.
// No sparse files, links, ownership, setuid or other host attributes travel.
func Pack(ctx context.Context, dir string) (Archive, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Archive{}, err
	}
	defer root.Close()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if name == "." {
			return nil
		}
		if strings.EqualFold(d.Name(), ".git") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		count++
		if count > maxEntries || !safeName(name) || buf.Len() > MaxWorkspace {
			return ErrInvalid
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if d.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0700})
		}
		if !info.Mode().IsRegular() || info.Size() > int64(MaxWorkspace-buf.Len()) {
			return ErrInvalid
		}
		file, e := root.Open(filepath.FromSlash(name))
		if e != nil {
			return e
		}
		defer file.Close()
		if e = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: info.Size(), Mode: int64(info.Mode().Perm())}); e != nil {
			return e
		}
		_, e = io.CopyN(tw, file, info.Size())
		return e
	})
	if err != nil || tw.Close() != nil || buf.Len() > MaxWorkspace {
		return Archive{}, ErrInvalid
	}
	return Archive{Bytes: buf.Bytes(), SHA256: Digest(buf.Bytes())}, nil
}

// Extract requires a newly allocated workspace. os.Root also protects
// Windows paths and rejects attempts to escape via reparse points.
func (a Archive) Extract(ctx context.Context, dir string) error {
	if len(a.Bytes) < 1024 || len(a.Bytes) > MaxWorkspace || Digest(a.Bytes) != a.SHA256 {
		return ErrInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	r := bytes.NewReader(a.Bytes)
	tr := tar.NewReader(r)
	for n := 0; ; n++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h, e := tr.Next()
		if e == io.EOF {
			for _, b := range a.Bytes[len(a.Bytes)-r.Len():] {
				if b != 0 {
					return ErrInvalid
				}
			}
			return nil
		}
		if e != nil || n >= maxEntries || h.Size < 0 || h.Size > int64(r.Len()) {
			return ErrInvalid
		}
		if h.Typeflag == tar.TypeDir {
			h.Name = strings.TrimSuffix(h.Name, "/")
			if h.Name == "." {
				continue
			}
		}
		h.Name = strings.TrimPrefix(h.Name, "./")
		if !safeName(h.Name) {
			return ErrInvalid
		}
		local, e := filepath.Localize(h.Name)
		if e != nil {
			return ErrInvalid
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if e = root.Mkdir(local, 0700); e != nil {
				return ErrInvalid
			}
		case tar.TypeReg:
			f, e := root.OpenFile(local, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600|os.FileMode(h.Mode)&0100)
			if e != nil {
				return ErrInvalid
			}
			_, e = io.CopyN(f, tr, h.Size)
			if f.Close() != nil || e != nil {
				return ErrInvalid
			}
		default:
			return ErrInvalid
		}
	}
}

// Replace validates the entire returned tree before switching the disposable
// job workspace. Never merge untrusted output over a controller checkout.
func (a Archive) Replace(ctx context.Context, dir string) error {
	staging, err := os.MkdirTemp(filepath.Dir(dir), "agent-return-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	incoming := filepath.Join(staging, "new")
	if err = os.Mkdir(incoming, 0700); err != nil {
		return err
	}
	if err = a.Extract(ctx, incoming); err != nil {
		return err
	}
	original := filepath.Join(staging, "old")
	if err = os.Rename(dir, original); err != nil {
		return err
	}
	if err = os.Rename(incoming, dir); err != nil {
		_ = os.Rename(original, dir)
		return err
	}
	return nil
}
