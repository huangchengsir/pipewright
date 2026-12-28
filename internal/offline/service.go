package offline

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/offline/bundle"
	"github.com/huangchengsir/pipewright/internal/productrelease"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

const area = "offline"

type Delivery struct {
	ID        string `json:"id"`
	Revision  int64  `json:"revision"`
	State     string `json:"state"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"createdAt"`
	bundle.Target
}

type record struct {
	Plan      string          `json:"plan"`
	Approval  string          `json:"approval"`
	Verified  bundle.Verified `json:"verified"`
	Size      int64           `json:"size"`
	CreatedAt int64           `json:"createdAt"`
	State     string          `json:"state"`
	Receipt   *bundle.Receipt `json:"receipt,omitempty"`
}

func (r record) view(rev int64) Delivery {
	return Delivery{r.Verified.ID, rev, r.State, r.Verified.Digest, r.Size, r.CreatedAt, r.Verified.Target}
}

type listResult struct {
	Configured bool       `json:"configured"`
	Items      []Delivery `json:"items"`
	Options    []option   `json:"options"`
}

func (s *Service) parse(ctx context.Context, team, project, action string, row deliverydb.Record) (record, error) {
	var r record
	if decode(row.Payload, &r) != nil || r.Verified.Team != team || r.Verified.Project != project || r.Verified.ID != row.ID || r.Verified.Validate() != nil {
		return record{}, ErrInvalid
	}
	if r.Receipt == nil {
		if r.State != "ready" && r.State != "pending" {
			return record{}, ErrInvalid
		}
	} else if r.Receipt.Result != r.State || r.Verified.CheckReceipt(*r.Receipt) != nil {
		return record{}, ErrInvalid
	}
	return r, s.access(ctx, r.Verified.Manifest, action)
}

func (s *Service) list(ctx context.Context, team, project string) (listResult, error) {
	out := listResult{Items: []Delivery{}, Options: []option{}}
	rows, e := deliverydb.New(s.db).List(ctx, team, area, project)
	if e != nil {
		return out, e
	}
	for _, row := range rows {
		if r, e := s.parse(ctx, team, project, "read", row); e == nil {
			out.Items = append(out.Items, r.view(row.Revision))
		}
	}
	slices.SortStableFunc(out.Items, func(a, b Delivery) int { return cmp.Compare(b.CreatedAt, a.CreatedAt) })
	entries, e := s.catalog()
	if e != nil {
		return out, nil
	}
	key, e := bundle.ReadKey(s.keyFile)
	if e != nil {
		return out, nil
	}
	defer clear(key)
	out.Configured = true
	pub := key.Public().(ed25519.PublicKey)
	for _, a := range entries {
		if a.Team != team || a.Project != project {
			continue
		}
		if o, e := s.available(ctx, a, "read", pub); e == nil {
			out.Options = append(out.Options, o)
		}
	}
	return out, nil
}

type request struct {
	Project  string          `json:"projectId"`
	Option   string          `json:"optionId"`
	Request  string          `json:"requestId"`
	ID       string          `json:"id"`
	Revision json.RawMessage `json:"revision"`
	Receipt  *bundle.Receipt `json:"receipt"`
}

func (s *Service) Handle(ctx context.Context, team, project, action string, payload json.RawMessage) (any, error) {
	var in request
	if decode(payload, &in) != nil || (in.Project != "" && in.Project != project) {
		return nil, ErrInvalid
	}
	permission := action
	if action == "list" || action == "preview" {
		permission = "read"
	}
	if err := s.scope(ctx, team, project, permission); err != nil {
		return nil, err
	}
	if team == "__single__" {
		ctx = productrelease.WithLegacySession(ctx)
	}
	switch action {
	case "list":
		return s.list(ctx, team, project)
	case "preview", "create":
		if in.Option == "" {
			return nil, ErrInvalid
		}
		key, e := bundle.ReadKey(s.keyFile)
		if e != nil {
			return nil, ErrUnavailable
		}
		defer clear(key)
		a, o, e := s.selectPlan(ctx, team, project, in.Option, permission, key.Public().(ed25519.PublicKey))
		if e != nil {
			return nil, e
		}
		if action == "preview" {
			return o, nil
		}
		var rev string
		id, e := uuid.Parse(in.Request)
		if e != nil || id.String() != in.Request || id == uuid.Nil || json.Unmarshal(in.Revision, &rev) != nil {
			return nil, ErrInvalid
		}
		if rev != o.Revision {
			return nil, ErrConflict
		}
		return s.create(ctx, a, o, id, key)
	case "receipt":
		if in.Receipt == nil {
			return nil, ErrInvalid
		}
		r, rev, e := s.existing(ctx, team, project, action, in)
		if e != nil {
			return nil, e
		}
		if r.State != "pending" || r.Verified.CheckReceipt(*in.Receipt) != nil {
			return nil, ErrInvalid
		}
		r.State = in.Receipt.Result
		r.Receipt = in.Receipt
		return s.save(ctx, r, rev, "receipt")
	}
	return nil, ErrInvalid
}

func (s *Service) existing(ctx context.Context, team, project, action string, in request) (record, int64, error) {
	var expected int64
	if in.ID == "" || json.Unmarshal(in.Revision, &expected) != nil || expected <= 0 {
		return record{}, 0, ErrInvalid
	}
	row, e := deliverydb.New(s.db).Get(ctx, team, area, project, in.ID)
	if e != nil {
		return record{}, 0, e
	}
	r, e := s.parse(ctx, team, project, action, row)
	if e != nil {
		return record{}, 0, e
	}
	if expected != row.Revision {
		return record{}, 0, ErrConflict
	}
	return r, row.Revision, nil
}

func (s *Service) save(ctx context.Context, r record, expected int64, action string) (Delivery, error) {
	m := r.Verified.Manifest
	var row deliverydb.Record
	e := configstate.WithWriteTxContext(ctx, s.db, func(tx context.Context, q configstate.DBTX) error {
		if err := configstate.CheckMaintenanceAdmission(tx, q); err != nil {
			return err
		}
		if err := tenancy.LockAuthorization(tx, s.db); err != nil {
			return err
		}
		if err := s.access(tx, m, action); err != nil {
			return err
		}
		if action == "create" {
			for _, f := range m.Files {
				if f.Kind() != "" && s.source(tx, f) != nil {
					return ErrUnavailable
				}
			}
		}
		var err error
		row, err = deliverydb.New(s.db).Put(tx, m.Team, area, m.Project, m.ID, expected, r)
		return err
	})
	if e != nil {
		return Delivery{}, e
	}
	return r.view(row.Revision), nil
}

func (s *Service) create(ctx context.Context, a approval, o option, requestID uuid.UUID, key ed25519.PrivateKey) (Delivery, error) {
	// A server-derived, scoped id keeps retries idempotent without exposing a
	// caller-supplied filename or allowing cross-team request collisions.
	scope, _ := json.Marshal([]string{area, a.Team, a.Project, requestID.String()})
	m := a.Manifest
	m.ID = uuid.NewHash(sha256.New(), uuid.NameSpaceOID, scope, 8).String()
	prior := func() (Delivery, error) {
		row, e := deliverydb.New(s.db).Get(ctx, a.Team, area, a.Project, m.ID)
		if e != nil {
			return Delivery{}, e
		}
		old, e := s.parse(ctx, a.Team, a.Project, "create", row)
		if e != nil || old.Approval != o.Revision {
			return Delivery{}, ErrConflict
		}
		return old.view(row.Revision), nil
	}
	if d, e := prior(); !errors.Is(e, sql.ErrNoRows) {
		return d, e
	}
	dir := filepath.Join(s.dir, "packages")
	if os.MkdirAll(dir, 0700) != nil {
		return Delivery{}, ErrUnavailable
	}
	tmp, e := os.CreateTemp(dir, ".building-")
	if e != nil {
		return Delivery{}, ErrUnavailable
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	// Keep every opened descriptor pinned until the signed private copy is
	// complete. Retention cannot replace the referenced bytes mid-stream.
	pinned := map[string]*os.File{}
	defer func() {
		for _, src := range pinned {
			src.Close()
		}
	}()
	for _, f := range m.Files {
		var src io.ReadCloser
		if f.Kind() == "jar" || f.Kind() == "dist" {
			src, e = s.artifacts.Open(f.SHA256)
		} else {
			src, e = os.Open(filepath.Join(s.dir, "assets", f.SHA256))
		}
		if e != nil {
			return Delivery{}, ErrUnavailable
		}
		file, ok := src.(*os.File)
		if !ok {
			src.Close()
			return Delivery{}, ErrUnavailable
		}
		pinned[f.Path] = file
	}
	h := sha256.New()
	e = bundle.Pack(io.MultiWriter(tmp, h), m, key, func(f bundle.File) (io.ReadCloser, error) {
		file := pinned[f.Path]
		if ctx.Err() != nil || !checkContent(file, f, m) {
			return nil, ErrUnavailable
		}
		if _, e := file.Seek(0, io.SeekStart); e != nil {
			return nil, e
		}
		return io.NopCloser(file), nil
	})
	if e != nil || tmp.Sync() != nil {
		return Delivery{}, ErrUnavailable
	}
	info, e := tmp.Stat()
	if e != nil || tmp.Close() != nil {
		return Delivery{}, ErrUnavailable
	}
	_, fresh, e := s.selectPlan(ctx, a.Team, a.Project, a.ID, "create", key.Public().(ed25519.PublicKey))
	if e != nil || fresh.Revision != o.Revision {
		return Delivery{}, ErrConflict
	}
	// Rotating the external key during a long package build invalidates the preview.
	active, e := bundle.ReadKey(s.keyFile)
	if e != nil {
		return Delivery{}, ErrUnavailable
	}
	same := active.Equal(key)
	clear(active)
	if !same {
		return Delivery{}, ErrConflict
	}
	sum := hex.EncodeToString(h.Sum(nil))
	// Digest naming also makes a racing retry publish the same bytes. Persist
	// approval evidence only after the complete private copy is durable.
	if os.Rename(tmp.Name(), filepath.Join(dir, sum+".pwb")) != nil {
		return Delivery{}, ErrUnavailable
	}
	r := record{Plan: a.ID, Approval: o.Revision, Verified: bundle.Verified{Manifest: m, Digest: sum}, Size: info.Size(), CreatedAt: time.Now().UnixMilli(), State: "ready"}
	d, e := s.save(ctx, r, 0, "create")
	if errors.Is(e, deliverydb.ErrConflict) {
		return prior()
	}
	return d, e
}

type checkedStream struct {
	file        *os.File
	check       func() error
	size        int64
	beforeFirst func() error
}

func (s *checkedStream) Size() int64  { return s.size }
func (s *checkedStream) Close() error { return s.file.Close() }
func (s *checkedStream) WriteTo(w io.Writer) (int64, error) {
	return io.CopyBuffer(w, struct{ io.Reader }{s}, make([]byte, 1<<20))
}
func (s *checkedStream) Read(p []byte) (int, error) {
	if err := s.check(); err != nil {
		return 0, err
	}
	if len(p) > 0 && s.beforeFirst != nil {
		if err := s.beforeFirst(); err != nil {
			return 0, err
		}
		s.beforeFirst = nil
	}
	return s.file.Read(p)
}

// Re-read both parts of the operator's digest-bound distribution approval.
// Source bytes may already have been pruned after the private copy was made.
func (s *Service) approvedIssuer(r record) (ed25519.PublicKey, error) {
	key, err := bundle.ReadKey(s.keyFile)
	if err != nil {
		return nil, ErrUnavailable
	}
	pub := key.Public().(ed25519.PublicKey)
	clear(key)
	entries, err := s.catalog()
	if err != nil {
		return nil, err
	}
	for _, a := range entries {
		if a.ID != r.Plan || a.Team != r.Verified.Team || a.Project != r.Verified.Project {
			continue
		}
		raw, _ := json.Marshal(a)
		if bundle.Hash(append(raw, pub...)) == r.Approval {
			return pub, nil
		}
	}
	return nil, ErrUnavailable
}

// Download authorizes every stream chunk and does not conflate dispatch
// with acceptance. Re-download is possible after an interrupted transfer.
func (s *Service) Download(ctx context.Context, team, project string, payload json.RawMessage) (io.ReadCloser, string, error) {
	var in request
	if decode(payload, &in) != nil || (in.Project != "" && in.Project != project) {
		return nil, "", ErrInvalid
	}
	if err := s.scope(ctx, team, project, "export"); err != nil {
		return nil, "", err
	}
	r, rev, e := s.existing(ctx, team, project, "export", in)
	if e != nil {
		return nil, "", e
	}
	if r.State != "ready" && r.State != "pending" {
		return nil, "", ErrConflict
	}
	pub, e := s.approvedIssuer(r)
	if e != nil || len(r.Verified.Digest) != 64 {
		return nil, "", ErrUnavailable
	}
	if _, e = hex.DecodeString(r.Verified.Digest); e != nil {
		return nil, "", ErrInvalid
	}
	src, e := os.Open(filepath.Join(s.dir, "packages", r.Verified.Digest+".pwb"))
	if e != nil {
		return nil, "", ErrUnavailable
	}
	ok := false
	defer func() {
		if !ok {
			src.Close()
		}
	}()
	verified, e := bundle.Verify(src, pub)
	if e != nil || verified.Digest != r.Verified.Digest || verified.ID != in.ID || verified.Team != team || verified.Project != project {
		return nil, "", ErrUnavailable
	}
	size, e := src.Seek(0, io.SeekCurrent)
	if e != nil || size != r.Size {
		return nil, "", ErrUnavailable
	}
	if _, e = src.Seek(0, io.SeekStart); e != nil {
		return nil, "", ErrUnavailable
	}
	check := func() error { return s.access(ctx, verified.Manifest, "export") }
	if err := check(); err != nil {
		return nil, "", err
	}
	recheck := func() error {
		_, err := s.approvedIssuer(r)
		return err
	}
	if err := recheck(); err != nil {
		return nil, "", err
	}
	if r.State == "ready" {
		r.State = "pending"
		if _, e = s.save(ctx, r, rev, "export"); e != nil {
			return nil, "", e
		}
	}
	ok = true
	return &checkedStream{file: src, check: check, size: size, beforeFirst: recheck}, verified.ID + ".pwb", nil
}
