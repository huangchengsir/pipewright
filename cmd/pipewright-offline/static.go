package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/offline/bundle"
)

// staticRuntime deploys a dist archive to an already running Compose web
// service. The web server mounts the release root read-only. Its preview
// listener must only be available to the operator on the local host.
type staticRuntime struct {
	config           bundle.StaticSite
	oldHash, newHash string
	app              bundle.File
	client           *http.Client
}

var composeService = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$")
var containerID = regexp.MustCompile("^[0-9a-f]{64}$")

func (s *staticRuntime) running(ctx context.Context) bool {
	c := s.config
	if !filepath.IsAbs(c.Docker) || !filepath.IsAbs(c.ComposeFile) || !composeService.MatchString(c.Service) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Docker, "compose", "--file", c.ComposeFile, "ps", "--status", "running", "-q", c.Service)
	cmd.Dir = filepath.Dir(c.ComposeFile)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LC_ALL=C", "DOCKER_HOST=unix:///var/run/docker.sock"}
	cmd.WaitDelay = 3 * time.Second
	out := &limited{remaining: 128}
	cmd.Stdout = out
	return cmd.Run() == nil && containerID.Match(bytes.TrimSpace(out.data))
}

func indexHash(r io.Reader) string {
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(r, (8<<20)+1))
	if e != nil || n == 0 || n > 8<<20 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *staticRuntime) healthy(ctx context.Context, version, want string) bool {
	if want == "" {
		return false
	}
	if s.client == nil {
		s.client = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	port, subpath := s.config.LivePort, ""
	if version != "" {
		port, subpath = s.config.PreviewPort, version+"/"
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/%sindex.html", port, subpath)
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e != nil {
		return false
	}
	req.Header.Set("Cache-Control", "no-cache")
	res, e := s.client.Do(req)
	if e != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK && indexHash(res.Body) == want
}

func staticFiles(src io.Reader, root *os.Root) error {
	gz, e := gzip.NewReader(src)
	if e != nil {
		return bundle.ErrInstall
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	seen := map[string]bool{}
	for len(seen) < 100000 {
		h, e := tr.Next()
		if e == io.EOF {
			var tail [1]byte
			n, e := gz.Read(tail[:])
			if n == 0 && e == io.EOF && seen["index.html"] {
				return nil
			}
			return bundle.ErrInstall
		}
		if e != nil {
			return bundle.ErrInstall
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !bundle.SafeDistPath(name, h.Typeflag == tar.TypeDir) || seen[name] || h.Size > 8<<30-total {
			return bundle.ErrInstall
		}
		seen[name] = true
		total += h.Size
		if h.Typeflag == tar.TypeDir {
			if root.MkdirAll(name, 0755) != nil {
				return bundle.ErrInstall
			}
			continue
		}
		if h.Typeflag != tar.TypeReg || root.MkdirAll(filepath.Dir(name), 0755) != nil {
			return bundle.ErrInstall
		}
		dst, e := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if e != nil {
			return bundle.ErrInstall
		}
		_, e = io.CopyN(dst, tr, h.Size)
		if e == nil {
			e = dst.Sync()
		}
		if dst.Close() != nil || e != nil {
			return bundle.ErrInstall
		}
	}
	return bundle.ErrInstall
}

func (s *staticRuntime) prepare(dir string, v bundle.Verified) error {
	data, e := os.ReadFile(filepath.Join(dir, "deploy.json"))
	var template struct{ Variables []string }
	if e != nil || json.Unmarshal(data, &template) != nil || len(template.Variables) > 0 {
		return bundle.ErrInstall
	}
	src, e := os.Open(filepath.Join(dir, s.app.Path))
	if e != nil {
		return bundle.ErrInstall
	}
	defer src.Close()
	releases := filepath.Join(s.config.Root, "releases")
	temp, e := os.MkdirTemp(releases, ".prepare-")
	if e != nil {
		return bundle.ErrInstall
	}
	owned, e := os.Lstat(temp)
	if e != nil {
		return bundle.ErrInstall
	}
	published := false
	defer func() {
		if !published {
			if current, err := os.Lstat(temp); err == nil && os.SameFile(owned, current) {
				os.RemoveAll(temp)
			}
		}
	}()
	hash, e := extractStatic(src, temp)
	if e != nil || os.Chmod(temp, 0755) != nil {
		return bundle.ErrInstall
	}
	if publishDirectory(temp, filepath.Join(releases, v.Version)) != nil {
		return bundle.ErrInstall
	}
	published = true
	s.newHash = hash
	return nil
}

func extractStatic(src io.Reader, dir string) (string, error) {
	root, e := os.OpenRoot(dir)
	if e != nil {
		return "", bundle.ErrInstall
	}
	defer root.Close()
	if staticFiles(src, root) != nil {
		return "", bundle.ErrInstall
	}
	index, e := root.Open("index.html")
	if e != nil {
		return "", bundle.ErrInstall
	}
	defer index.Close()
	hash := indexHash(index)
	if hash == "" {
		return "", bundle.ErrInstall
	}
	// The installer may have umask 077 while the read-only web server uses
	// a different UID. Normalize only validated public assets in the private
	// staging tree. Never change the process umask or the site state directory.
	if err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			return root.Chmod(name, 0755)
		}
		if !entry.Type().IsRegular() {
			return bundle.ErrInstall
		}
		return root.Chmod(name, 0644)
	}); err != nil {
		return "", bundle.ErrInstall
	}
	return hash, nil
}

func (s *staticRuntime) current() string {
	target, _ := os.Readlink(filepath.Join(s.config.Root, "live"))
	return target
}

func (s *staticRuntime) change(expected, next string) error {
	dir := s.config.Root
	if s.current() != expected {
		return bundle.ErrReconcile
	}
	temporary := filepath.Join(dir, ".pipewright-next")
	if e := os.Symlink(next, temporary); e != nil {
		return bundle.ErrReconcile
	}
	defer os.Remove(temporary)
	if s.current() != expected || os.Rename(temporary, filepath.Join(dir, "live")) != nil {
		return bundle.ErrReconcile
	}
	f, e := os.Open(dir)
	if e != nil {
		return bundle.ErrReconcile
	}
	defer f.Close()
	if f.Sync() != nil {
		return bundle.ErrReconcile
	}
	return nil
}

func (s *staticRuntime) Phase(ctx context.Context, phase, dir string, v bundle.Verified) error {
	c := s.config
	old, next := filepath.Join("releases", v.Baseline), filepath.Join("releases", v.Version)
	switch phase {
	case "preflight":
		if v.Platform != "compose" || !filepath.IsAbs(c.Root) || c.LivePort == 0 || c.PreviewPort == 0 || c.LivePort == c.PreviewPort || s.current() != old {
			return bundle.ErrPreflight
		}
		releases, e := os.Lstat(filepath.Join(c.Root, "releases"))
		if e != nil || !releases.IsDir() || releases.Mode().Perm()&0022 != 0 {
			return bundle.ErrPreflight
		}
		if _, e = os.Lstat(filepath.Join(c.Root, next)); !errors.Is(e, os.ErrNotExist) {
			return bundle.ErrPreflight
		}
		s.app = bundle.File{}
		for _, f := range v.Files {
			if strings.HasPrefix(f.Path, "migrations/") {
				return bundle.ErrPreflight
			}
			if f.Kind() != "" {
				if f.Kind() != "dist" || s.app.Path != "" {
					return bundle.ErrPreflight
				}
				s.app = f
			}
		}
		if s.app.Path == "" || !s.running(ctx) {
			return bundle.ErrPreflight
		}
		live, e := os.Open(filepath.Join(c.Root, old, "index.html"))
		if e != nil {
			return bundle.ErrPreflight
		}
		defer live.Close()
		s.oldHash = indexHash(live)
		if !s.healthy(ctx, "", s.oldHash) || !s.healthy(ctx, v.Baseline, s.oldHash) {
			return bundle.ErrPreflight
		}
	case "prepare":
		return s.prepare(dir, v)
	case "start":
		if !s.running(ctx) {
			return bundle.ErrInstall
		}
	case "health":
		if !s.healthy(ctx, v.Version, s.newHash) {
			return bundle.ErrInstall
		}
	case "switch":
		return s.change(old, next)
	case "verify":
		if s.current() != next || !s.healthy(ctx, "", s.newHash) {
			return bundle.ErrInstall
		}
	case "restore":
		if s.current() != old {
			return s.change(next, old)
		}
	case "verify-restored":
		if s.current() != old || !s.healthy(ctx, "", s.oldHash) {
			return bundle.ErrReconcile
		}
	default:
		return bundle.ErrInstall
	}
	return nil
}
