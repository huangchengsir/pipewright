package offline

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/artifactstore"
	"github.com/huangchengsir/pipewright/internal/offline/bundle"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func payload(t *testing.T, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func TestApprovedReleaseThroughReceipt(t *testing.T) {
	ctx := t.Context()
	db := storetest.OpenDB(t)
	dir := t.TempDir()
	cas, e := artifactstore.New(filepath.Join(dir, "store"))
	if e != nil {
		t.Fatal(e)
	}
	var jar bytes.Buffer
	writer := zip.NewWriter(&jar)
	entry, e := writer.Create("shop/Main.class")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = entry.Write([]byte("test release artifact")); e != nil {
		t.Fatal(e)
	}
	if e = writer.Close(); e != nil {
		t.Fatal(e)
	}
	stored := jar.Bytes()
	hash, size, e := cas.Put(bytes.NewReader(stored))
	if e != nil {
		t.Fatal(e)
	}
	keyFile := filepath.Join(dir, "test.key")
	issuer, e := bundle.NewKey(keyFile)
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("PIPEWRIGHT_OFFLINE_SIGNING_KEY_FILE", keyFile)
	denied := false
	svc := New(db, cas, dir, nil, func(ctx context.Context, id string) error {
		if denied || id != "web" {
			return tenancy.ErrForbidden
		}
		return nil
	})
	sql := func(query string, args ...any) {
		t.Helper()
		if _, e := db.ExecContext(ctx, query, args...); e != nil {
			t.Fatal(e)
		}
	}
	sha := strings.Repeat("a", 40)
	sql("INSERT INTO credentials(id,name,type,ciphertext,masked_value,created_at,updated_at) VALUES ('cred','test','git_token',?,'x','2026','2026')", []byte("test"))
	sql("INSERT INTO projects(id,name,repo_url,credential_id,created_at,updated_at) VALUES ('web','web','https://example.invalid/repo','cred','2026','2026')")
	sql("INSERT INTO pipeline_runs(id,project_id,status,created_at,resolved_commit_sha,execution_mode) VALUES('run','web','success','2026',?,'real')", sha)
	sql("INSERT INTO run_artifacts(id,run_id,type,name,reference,size_bytes,metadata_json,created_at) VALUES ('art','run','jar','web',?,?,?,'2026')", hash, size, `{"stored":true,"format":"file"}`)
	const team = "__single__"
	const project = "web"
	list := func() listResult {
		t.Helper()
		res, e := svc.Handle(ctx, team, project, "list", []byte("{}"))
		if e != nil {
			t.Fatal(e)
		}
		return res.(listResult)
	}
	if list().Configured {
		t.Fatal("enabled without catalog")
	}
	customer, receiptKey, _ := ed25519.GenerateKey(nil)
	a := approval{Redistributable: true, SensitiveReview: "passed", Manifest: bundle.Manifest{ID: "plan", Format: 1, Team: team, Project: project, ReceiptKey: customer, Target: bundle.Target{
		Customer: "store-1", Version: "2", Baseline: "1", Arch: "arm64", Platform: "kubernetes", Files: []bundle.File{{Path: "apps/shop.jar", Project: project, Run: "run", Artifact: "art", SHA256: hash, Size: size, Commit: sha}},
	}}}
	assets := filepath.Join(svc.dir, "assets")
	if e = os.MkdirAll(assets, 0700); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"deploy.json", "recovery.md", "variables.md", "LICENSE", "THIRD-PARTY", "prerequisites.md", "pipewright-offline"} {
		data := []byte(name)
		if name == "deploy.json" {
			data = []byte(`{"platform":"kubernetes","variables":["APP_SECRET"]}`)
		}
		if name == "pipewright-offline" {
			data = make([]byte, 20)
			copy(data, "\x7fELF\x02\x01")
			data[18] = 183
		}
		f := bundle.File{Path: name, Size: int64(len(data)), SHA256: bundle.Hash(data)}
		if e = os.WriteFile(filepath.Join(assets, f.SHA256), data, 0600); e != nil {
			t.Fatal(e)
		}
		a.Files = append(a.Files, f)
	}
	write := func() {
		if e := os.WriteFile(filepath.Join(svc.dir, "catalog.json"), payload(t, []approval{a}), 0600); e != nil {
			t.Fatal(e)
		}
	}
	write()
	if len(list().Options) != 0 {
		t.Fatal("unapproved run")
	}
	sql("INSERT INTO run_approvals(id,run_id,stage_id,status,created_at) VALUES ('gate','run','release','approved','2026')")
	a.Redistributable = false
	write()
	if len(list().Options) != 0 {
		t.Fatal("license bypass")
	}
	a.Redistributable = true
	a.SensitiveReview = "unresolved"
	write()
	if len(list().Options) != 0 {
		t.Fatal("sensitivity bypass")
	}
	a.SensitiveReview = "passed"
	write()
	if len(list().Options) != 1 {
		t.Fatal("missing approved release")
	}
	preview, e := svc.Handle(ctx, team, project, "preview", []byte(`{"optionId":"plan"}`))
	if e != nil {
		t.Fatal(e)
	}
	plan := preview.(option)
	req := payload(t, map[string]any{"optionId": "plan", "revision": plan.Revision, "requestId": uuid.NewString()})
	create := func() (Delivery, error) {
		got, e := svc.Handle(ctx, team, project, "create", req)
		if e != nil {
			return Delivery{}, e
		}
		return got.(Delivery), nil
	}
	a.Customer = "wrong"
	write()
	if _, e = create(); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	a.Customer = "store-1"
	write()
	created, e := create()
	if e != nil || created.State != "ready" || created.Revision != 1 {
		t.Fatal(e, created)
	}
	again, e := create()
	if e != nil || again.ID != created.ID || len(list().Items) != 1 {
		t.Fatal(e)
	}
	get := payload(t, map[string]any{"id": created.ID, "revision": created.Revision})
	if _, _, e := svc.Download(ctx, "other", project, get); e == nil {
		t.Fatal("cross team")
	}
	if _, _, e := svc.Download(ctx, team, "other", get); e == nil {
		t.Fatal("cross project")
	}
	// After creation the private signed copy is independent of CAS retention.
	if e = cas.RemoveUnreferenced(hash, size); e != nil {
		t.Fatal(e)
	}
	// Revoke the approval at the post-verification authorization boundary.
	priorAuthorize := svc.authorize
	checks := 0
	svc.authorize = func(ctx context.Context, id string) error {
		checks++
		if checks == 3 {
			a.Redistributable = false
			write()
		}
		return priorAuthorize(ctx, id)
	}
	if stream, _, err := svc.Download(ctx, team, project, get); stream != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal("revoked while verifying", err)
	}
	svc.authorize = priorAuthorize
	a.Redistributable = true
	write()
	if list().Items[0].State != "ready" {
		t.Fatal("revoked export changed state")
	}
	stream, _, e := svc.Download(ctx, team, project, get)
	if e != nil {
		t.Fatal(e)
	}
	defer stream.Close()
	if stream.(interface{ Size() int64 }).Size() != created.Size {
		t.Fatal("wrong stream length")
	}
	assertBlocked := func() {
		t.Helper()
		if n, err := stream.Read(make([]byte, 1)); n != 0 || !errors.Is(err, ErrUnavailable) {
			t.Fatal("revoked export emitted data", n, err)
		}
	}
	a.SensitiveReview = "unresolved"
	write()
	assertBlocked()
	a.SensitiveReview = "passed"
	write()
	rotated := filepath.Join(dir, "rotated.key")
	if _, err := bundle.NewKey(rotated); err != nil {
		t.Fatal(err)
	}
	svc.keyFile = rotated
	assertBlocked()
	svc.keyFile = keyFile
	denied = true
	if _, e = stream.Read(make([]byte, 1)); !errors.Is(e, tenancy.ErrForbidden) {
		t.Fatal("revocation", e)
	}
	denied = false
	raw, e := io.ReadAll(stream)
	if e != nil || int64(len(raw)) != created.Size {
		t.Fatal(e)
	}
	pub, _ := base64.StdEncoding.DecodeString(issuer)
	v, e := bundle.Verify(bytes.NewReader(raw), pub)
	if e != nil || v.Digest != created.Digest || !bytes.Contains(raw, stored) {
		t.Fatal("invalid download", e)
	}
	current := list().Items[0]
	if current.State != "pending" || current.Revision != 2 {
		t.Fatal(current)
	}
	outcome := bundle.Outcome{ID: v.ID, Customer: v.Customer, Version: v.Version, Baseline: v.Baseline, Digest: v.Digest, Result: "installed"}
	sign := func(o bundle.Outcome) bundle.Receipt {
		return bundle.Receipt{Outcome: o, Signature: ed25519.Sign(receiptKey, append([]byte("Pipewright/receipt/1\x00"), payload(t, o)...))}
	}
	receive := func(r bundle.Receipt) error {
		_, e := svc.Handle(ctx, team, project, "receipt", payload(t, map[string]any{"id": v.ID, "revision": current.Revision, "receipt": r}))
		return e
	}
	wrong := outcome
	wrong.Customer = "elsewhere"
	if receive(sign(wrong)) == nil {
		t.Fatal("wrong customer")
	}
	if e = receive(sign(outcome)); e != nil {
		t.Fatal(e)
	}
	if receive(sign(outcome)) == nil || list().Items[0].State != "installed" {
		t.Fatal("replayed receipt")
	}
}
