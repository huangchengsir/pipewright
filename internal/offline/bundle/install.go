package bundle

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	ErrPreflight    = errors.New("offline: site, baseline, disk or runtime check failed")
	ErrConfirmation = errors.New("offline: confirm digest, maintenance window, backup and recovery plan")
	ErrReconcile    = errors.New("offline: an interrupted or uncertain installation requires local reconciliation")
	ErrInstall      = errors.New("offline: installation did not complete; inspect the signed result")
)

// Site comes from the trusted local operator, never from the package.
type Site struct {
	Team     string      `json:"teamId"`
	Project  string      `json:"projectId"`
	Customer string      `json:"customer"`
	Platform string      `json:"platform"`
	Baseline string      `json:"baseline"`
	Issuer   []byte      `json:"issuer"`
	StateDir string      `json:"stateDir"`
	KeyFile  string      `json:"keyFile"`
	Backup   string      `json:"backup"`
	Drill    string      `json:"drill"`
	Driver   string      `json:"driver"`
	Static   *StaticSite `json:"static,omitempty"`
}

// StaticSite selects an existing Compose service with a versioned static
// content mount. All paths and ports are site-local, never provided by a PWB.
type StaticSite struct {
	Root        string `json:"root"`
	Docker      string `json:"docker"`
	ComposeFile string `json:"composeFile"`
	Service     string `json:"service"`
	LivePort    uint16 `json:"livePort"`
	PreviewPort uint16 `json:"previewPort"`
}

type Confirmation struct {
	Digest       string
	Window       bool
	Backup       string
	Drill        string
	Irreversible bool
}

// Runtime is a separately trusted, site-local deployment controller. Phase
// names are fixed by this installer. No payload is executed by the installer.
type Runtime interface {
	Phase(context.Context, string, string, Verified) error
}

type Installer struct {
	Site    Site
	Runtime Runtime
	// Injected only in package tests for non-Linux hosts.
	host func(string, int64) error
}

func (i Installer) inspect(r io.Reader, key ed25519.PrivateKey) (Verified, error) {
	s := i.Site
	v, err := Verify(r, s.Issuer)
	if err != nil {
		return Verified{}, err
	}
	if s.Customer != v.Customer || s.Project != v.Project || s.Team != v.Team || s.Platform != v.Platform ||
		!filepath.IsAbs(s.StateDir) || i.Runtime == nil || len(key) != ed25519.PrivateKeySize || !bytes.Equal(key.Public().(ed25519.PublicKey), v.ReceiptKey) {
		return Verified{}, ErrPreflight
	}
	return v, nil
}

func (i Installer) check(ctx context.Context, v Verified) error {
	s := i.Site
	if s.Baseline != v.Baseline || !identifier.MatchString(s.Backup) || !identifier.MatchString(s.Drill) {
		return ErrPreflight
	}
	check := i.host
	if check == nil {
		check = func(dir string, size int64) error {
			if runtime.GOOS != "linux" || runtime.GOARCH != v.Arch {
				return ErrPreflight
			}
			return space(dir, size)
		}
	}
	if check(s.StateDir, v.Size()+(16<<20)) != nil || i.Runtime.Phase(ctx, "preflight", "", v) != nil {
		return ErrPreflight
	}
	return nil
}

func (i Installer) Preflight(ctx context.Context, r io.Reader, key ed25519.PrivateKey) (Verified, error) {
	v, e := i.inspect(r, key)
	if e != nil {
		return Verified{}, e
	}
	if e = settlePending(i.Site.StateDir, v, false); e != nil {
		return Verified{}, ErrReconcile
	}
	return v, i.check(ctx, v)
}

// writeState publishes a complete phase journal atomically. Directory fsync on
// Linux makes the intent durable before any side effect begins.
func writeState(dir, path string, value any) error {
	tmp, e := os.CreateTemp(dir, ".journal-")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if e = json.NewEncoder(tmp).Encode(value); e != nil {
		return e
	}
	if e = tmp.Sync(); e != nil {
		return e
	}
	if e = tmp.Close(); e != nil {
		return e
	}
	if e = os.Rename(tmp.Name(), filepath.Join(dir, path)); e != nil {
		return e
	}
	return syncDir(dir)
}

func stage(r io.Reader, v Verified, dir string, issuer []byte) error {
	root, e := os.OpenRoot(dir)
	if e != nil {
		return e
	}
	defer root.Close()
	for _, d := range []string{"apps", "migrations"} {
		if root.Mkdir(d, 0700) != nil {
			return ErrInvalid
		}
	}
	got, e := read(r, issuer, func(f File) (io.WriteCloser, error) {
		return root.OpenFile(f.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	})
	if e != nil || got.Digest != v.Digest {
		return ErrInvalid
	}
	return writeState(dir, "manifest.json", got)
}

type journal struct {
	Digest  string   `json:"digest"`
	Phase   string   `json:"phase"`
	Backup  string   `json:"backup"`
	Drill   string   `json:"drill"`
	Staging string   `json:"staging"`
	Steps   []string `json:"steps"`
}

func receiptName(id string) string { return "receipt-" + Hash([]byte(id)) + ".json" }

// A crash after publishing the receipt but before removing pending.json leaves
// a completed intent. Only a matching signed terminal result can retire it.
// Preflight performs the same check read-only. Removing it requires the lock.
func settlePending(dir string, v Verified, remove bool) error {
	path := filepath.Join(dir, "pending.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return ErrReconcile
	}
	raw, err := os.ReadFile(path)
	var pending journal
	if err != nil || json.Unmarshal(raw, &pending) != nil || !digest.MatchString(pending.Digest) {
		return ErrReconcile
	}
	if pending.Digest != v.Digest {
		if !identifier.MatchString(pending.Staging) || !strings.HasPrefix(pending.Staging, "stage-") {
			return ErrReconcile
		}
		raw, err = os.ReadFile(filepath.Join(dir, pending.Staging, "manifest.json"))
		var prior Verified
		if err != nil || json.Unmarshal(raw, &prior) != nil || prior.Validate() != nil || prior.Digest != pending.Digest ||
			prior.Customer != v.Customer || prior.Team != v.Team || prior.Project != v.Project || prior.Platform != v.Platform || !bytes.Equal(prior.ReceiptKey, v.ReceiptKey) {
			return ErrReconcile
		}
		v = prior
	}
	raw, err = os.ReadFile(filepath.Join(dir, receiptName(v.ID)))
	var out Receipt
	if err != nil || json.Unmarshal(raw, &out) != nil || v.CheckReceipt(out) != nil || out.Result == "unknown" {
		return ErrReconcile
	}
	if remove && (os.Remove(path) != nil || syncDir(dir) != nil) {
		return ErrReconcile
	}
	return nil
}

func (i Installer) Install(ctx context.Context, r io.ReadSeeker, key ed25519.PrivateKey, c Confirmation) (Receipt, error) {
	v, err := i.inspect(r, key)
	if err != nil {
		return Receipt{}, err
	}
	if c.Digest != v.Digest || !c.Window || !identifier.MatchString(c.Backup) || !identifier.MatchString(c.Drill) || c.Backup != i.Site.Backup || c.Drill != i.Site.Drill || (v.Irreversible && !c.Irreversible) {
		return Receipt{}, ErrConfirmation
	}
	dir := i.Site.StateDir
	unlock, err := lock(dir)
	if err != nil {
		return Receipt{}, ErrReconcile
	}
	defer unlock()
	receiptPath := receiptName(v.ID)
	// A replay can recover a previously issued receipt without touching the
	// runtime or re-running migration, even if the installed baseline changed.
	if old, e := os.ReadFile(filepath.Join(dir, receiptPath)); e == nil {
		var out Receipt
		if json.Unmarshal(old, &out) != nil || v.CheckReceipt(out) != nil {
			return Receipt{}, ErrReconcile
		}
		if out.Result == "unknown" || settlePending(dir, v, true) != nil {
			return out, ErrReconcile
		}
		if out.Result != "installed" {
			return out, ErrInstall
		}
		return out, nil
	} else if !os.IsNotExist(e) {
		return Receipt{}, ErrReconcile
	}
	if e := settlePending(dir, v, true); e != nil {
		return Receipt{}, ErrReconcile
	}
	if e := i.check(ctx, v); e != nil {
		return Receipt{}, e
	}
	if _, err = r.Seek(0, io.SeekStart); err != nil {
		return Receipt{}, ErrInvalid
	}
	staging, err := os.MkdirTemp(dir, "stage-")
	if err != nil {
		return Receipt{}, ErrPreflight
	}
	if err = stage(r, v, staging, i.Site.Issuer); err != nil {
		os.RemoveAll(staging)
		return Receipt{}, err
	}
	j := journal{Digest: v.Digest, Backup: c.Backup, Drill: c.Drill, Staging: filepath.Base(staging)}
	phase := func(name string) error {
		j.Phase = name
		if ctx.Err() != nil || writeState(dir, "pending.json", j) != nil {
			return ErrReconcile
		}
		if err := i.Runtime.Phase(ctx, name, staging, v); err != nil {
			return err
		}
		j.Steps = append(j.Steps, name)
		return nil
	}
	result := "installed"
	phases := []string{"prepare"}
	for _, f := range v.Files {
		if filepath.Ext(f.Path) == ".sql" {
			phases = append(phases, "migrate")
			break
		}
	}
	phases = append(phases, "start", "health", "switch", "verify")
	for _, name := range phases {
		e := phase(name)
		if e == nil {
			continue
		}
		result = "unknown"
		// No automatic replay after a timeout, cancellation, uncertain side effect
		// or non-reversible data change. Restored requires a separate live check.
		if !errors.Is(e, ErrReconcile) && ctx.Err() == nil {
			if name == "prepare" {
				result = "failed"
			} else if !v.Irreversible && phase("restore") == nil && phase("verify-restored") == nil {
				result = "restored"
			}
		}
		break
	}
	out, err := v.sign(result, key)
	j.Phase = result
	if err != nil || writeState(dir, "history-"+Hash([]byte(v.ID))+".json", j) != nil || writeState(dir, receiptPath, out) != nil {
		return Receipt{}, ErrReconcile
	}
	if result == "unknown" {
		return out, ErrReconcile
	}
	if settlePending(dir, v, true) != nil {
		return out, ErrReconcile
	}
	if result != "installed" {
		return out, ErrInstall
	}
	return out, nil
}
