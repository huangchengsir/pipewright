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
	"slices"
	"strings"
	"testing"
)

type runtimeProbe struct {
	t     *testing.T
	calls []string
	fail  string
	err   error
}

func (p *runtimeProbe) Phase(_ context.Context, phase, dir string, v Verified) error {
	p.calls = append(p.calls, phase)
	if phase != "preflight" {
		data, e := os.ReadFile(filepath.Join(dir, "apps", "web.jar"))
		if e != nil || string(data) != "apps/web.jar" {
			p.t.Fatal("invalid staged bytes", e)
		}
		if _, e = os.Stat(filepath.Join(filepath.Dir(dir), "pending.json")); e != nil {
			p.t.Fatal("missing journal", e)
		}
	}
	if p.fail == phase {
		return p.err
	}
	return nil
}

func fixture(t *testing.T, irreversible bool) (Installer, *runtimeProbe, []byte, ed25519.PrivateKey, Confirmation) {
	t.Helper()
	issuer, secret, _ := ed25519.GenerateKey(nil)
	pub, key, _ := ed25519.GenerateKey(nil)
	m := Manifest{Format: 1, ID: "order-1", Team: "team", Project: "web", ReceiptKey: pub, Target: Target{Customer: "客户甲", Platform: "compose", Arch: "amd64", Version: "1.1", Baseline: "1.0", Irreversible: irreversible}}
	// Choose an actual mismatched architecture for the native preflight case.
	if runtime.GOARCH == "amd64" {
		m.Arch = "arm64"
	}
	for _, name := range []string{"deploy.json", "recovery.md", "variables.md", "LICENSE", "THIRD-PARTY", "prerequisites.md", "pipewright-offline", "migrations/001.sql", "apps/web.jar"} {
		f := File{Path: name, SHA256: Hash([]byte(name)), Size: int64(len(name))}
		if f.Kind() != "" {
			f.Project = m.Project
			f.Run = "run"
			f.Artifact = "artifact"
			f.Commit = strings.Repeat("a", 40)
		}
		m.Files = append(m.Files, f)
	}
	var buf bytes.Buffer
	err := Pack(&buf, m, secret, func(f File) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(f.Path)), nil })
	if err != nil {
		t.Fatal(err)
	}
	p := &runtimeProbe{t: t}
	i := Installer{Site: Site{Team: m.Team, Project: m.Project, Customer: m.Customer, Platform: m.Platform, Baseline: m.Baseline, Issuer: issuer, StateDir: t.TempDir(), Backup: "backup-1", Drill: "drill-1"}, Runtime: p, host: func(string, int64) error { return nil }}
	return i, p, buf.Bytes(), key, Confirmation{Hash(buf.Bytes()), true, "backup-1", "drill-1", irreversible}
}

func TestSignedPackageAndReplay(t *testing.T) {
	i, p, b, key, c := fixture(t, false)
	v, e := i.Preflight(t.Context(), bytes.NewReader(b), key)
	if e != nil || v.Digest != c.Digest {
		t.Fatal(e)
	}
	entries, _ := os.ReadDir(i.Site.StateDir)
	if len(entries) != 0 {
		t.Fatal("preflight writes")
	}
	r, e := i.Install(t.Context(), bytes.NewReader(b), key, c)
	if e != nil || r.Result != "installed" || v.CheckReceipt(r) != nil {
		t.Fatal(e)
	}
	i.Site.Baseline = v.Version
	again, e := i.Install(t.Context(), bytes.NewReader(b), key, c)
	if e != nil || !bytes.Equal(again.Signature, r.Signature) || !slices.Equal(p.calls, []string{"preflight", "preflight", "prepare", "migrate", "start", "health", "switch", "verify"}) {
		t.Fatal(p.calls, e)
	}
	for _, bad := range []func(*Receipt){
		func(r *Receipt) { r.Customer = "客户乙" }, func(r *Receipt) { r.Digest = Hash(nil) }, func(r *Receipt) { r.Result = "failed" }, func(r *Receipt) { r.ID = "another" },
	} {
		altered := r
		bad(&altered)
		if v.CheckReceipt(altered) == nil {
			t.Fatal("accepted altered receipt")
		}
	}
	data, _ := json.Marshal(r)
	if bytes.Contains(data, []byte("backup-1")) || bytes.Contains(data, []byte("drill-1")) {
		t.Fatal("local evidence in receipt")
	}
}

func TestRejectBeforeInstall(t *testing.T) {
	for _, which := range []string{"corrupt", "truncated", "trailing", "signature", "issuer", "customer", "baseline", "key", "backup", "drill", "disk", "window", "irreversible", "digest", "platform", "arch", "interrupted", "runtime"} {
		t.Run(which, func(t *testing.T) {
			i, p, b, key, c := fixture(t, true)
			switch which {
			case "corrupt":
				b[len(b)-1] ^= 1
			case "truncated":
				b = b[:len(b)-1]
			case "trailing":
				b = append(b, 0)
			case "signature":
				b[5] ^= 1
			case "issuer":
				i.Site.Issuer, _, _ = ed25519.GenerateKey(nil)
			case "customer":
				i.Site.Customer = "other"
			case "baseline":
				i.Site.Baseline = "wrong"
			case "key":
				_, key, _ = ed25519.GenerateKey(nil)
			case "backup":
				c.Backup = "wrong-backup"
			case "drill":
				c.Drill = ""
			case "disk":
				i.host = func(string, int64) error { return ErrPreflight }
			case "window":
				c.Window = false
			case "irreversible":
				c.Irreversible = false
			case "digest":
				c.Digest = Hash(nil)
			case "platform":
				i.Site.Platform = "kubernetes"
			case "arch":
				i.host = nil
			case "interrupted":
				if e := os.WriteFile(filepath.Join(i.Site.StateDir, "pending.json"), []byte("{}"), 0600); e != nil {
					t.Fatal(e)
				}
			case "runtime":
				p.fail = "preflight"
				p.err = ErrPreflight
			}
			r, e := i.Install(t.Context(), bytes.NewReader(b), key, c)
			if e == nil || r.ID != "" || len(p.calls) > 1 || (len(p.calls) == 1 && p.calls[0] != "preflight") {
				t.Fatal(which, p.calls, e)
			}
			entries, _ := os.ReadDir(i.Site.StateDir)
			if len(entries) != 0 && which != "interrupted" {
				t.Fatal("unexpected write")
			}
		})
	}
}

func TestResultAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		phase, result string
		irr           bool
		err           error
	}{
		{"health", "restored", false, ErrInstall},
		{"prepare", "failed", false, ErrInstall},
		{"migrate", "unknown", true, ErrInstall},
		{"switch", "unknown", false, ErrReconcile},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			i, p, b, key, c := fixture(t, tc.irr)
			p.fail, p.err = tc.phase, tc.err
			out, e := i.Install(t.Context(), bytes.NewReader(b), key, c)
			v, _ := Verify(bytes.NewReader(b), i.Site.Issuer)
			if e == nil || out.Result != tc.result || v.CheckReceipt(out) != nil {
				t.Fatal(e, p.calls, out.Result)
			}
			if tc.result == "unknown" && (!errors.Is(e, ErrReconcile) || slices.Contains(p.calls, "restore")) {
				t.Fatal(e, p.calls)
			}
			if tc.result == "unknown" {
				count := len(p.calls)
				replayed, err := i.Install(t.Context(), bytes.NewReader(b), key, c)
				if !errors.Is(err, ErrReconcile) || replayed.Result != "unknown" || len(p.calls) != count {
					t.Fatal("unknown receipt lost reconciliation state", err)
				}
				if _, err = os.Stat(filepath.Join(i.Site.StateDir, "pending.json")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.phase == "health" && (slices.Contains(p.calls, "switch") || !slices.Contains(p.calls, "verify-restored")) {
				t.Fatal(p.calls)
			}
		})
	}
}

func TestRecoverTerminalReceiptAfterInterruptedJournalCleanup(t *testing.T) {
	i, p, b, key, c := fixture(t, false)
	out, e := i.Install(t.Context(), bytes.NewReader(b), key, c)
	if e != nil {
		t.Fatal(e)
	}
	dir := i.Site.StateDir
	count := len(p.calls)
	raw, e := os.ReadFile(filepath.Join(dir, "history-"+Hash([]byte(out.ID))+".json"))
	if e != nil {
		t.Fatal(e)
	}
	var j journal
	if json.Unmarshal(raw, &j) != nil {
		t.Fatal("bad history")
	}
	j.Phase = "verify"
	restore := func() {
		if e := writeState(dir, "pending.json", j); e != nil {
			t.Fatal(e)
		}
	}
	restore()
	again, e := i.Install(t.Context(), bytes.NewReader(b), key, c)
	if e != nil || !bytes.Equal(again.Signature, out.Signature) || len(p.calls) != count {
		t.Fatal("replayed deployment", e)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("stale journal", err)
	}
	restore()
	next, e := Verify(bytes.NewReader(b), i.Site.Issuer)
	if e != nil {
		t.Fatal(e)
	}
	next.Digest = Hash([]byte("next release"))
	if e = settlePending(dir, next, false); e != nil {
		t.Fatal("subsequent preflight blocked", e)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); err != nil {
		t.Fatal("preflight mutated journal")
	}
	if e = settlePending(dir, next, true); e != nil {
		t.Fatal(e)
	}
	j.Digest = Hash([]byte("unrelated"))
	restore()
	if _, e = i.Install(t.Context(), bytes.NewReader(b), key, c); !errors.Is(e, ErrReconcile) {
		t.Fatal("cleared unrelated intent", e)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); err != nil {
		t.Fatal(err)
	}
}

func TestManifestAllowList(t *testing.T) {
	i, _, b, _, _ := fixture(t, false)
	v, e := Verify(bytes.NewReader(b), i.Site.Issuer)
	if e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"apps/../../config.jar", "/foo.jar", "apps/..\\x.jar", "secrets.json", "apps/.env", "apps/a/b.jar", "migrations/../x.sql", "apps/driver.dll"} {
		v.Files[len(v.Files)-1].Path = name
		if v.Validate() == nil {
			t.Fatalf("accepted %q", name)
		}
	}
}
