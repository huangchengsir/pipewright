// Package offline publishes full, pre-approved, air-gapped releases. Online
// requests select a server-owned plan. They cannot supply paths, keys or bytes.
package offline

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/huangchengsir/pipewright/internal/artifactstore"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/offline/bundle"
	"github.com/huangchengsir/pipewright/internal/productrelease"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

var (
	ErrInvalid     = errors.New("offline: invalid request")
	ErrUnavailable = errors.New("offline: approved artifacts or signing configuration unavailable")
	ErrConflict    = errors.New("offline: delivery changed")
)

type Service struct {
	db        *sql.DB
	artifacts *artifactstore.Store
	dir       string
	releases  *productrelease.Service
	authorize func(context.Context, string) error
	keyFile   string
}

func New(db *sql.DB, artifacts *artifactstore.Store, dataDir string, releases *productrelease.Service, authorize func(context.Context, string) error) *Service {
	return &Service{db: db, artifacts: artifacts, dir: filepath.Join(dataDir, "offline"), releases: releases, authorize: authorize, keyFile: os.Getenv("PIPEWRIGHT_OFFLINE_SIGNING_KEY_FILE")}
}

// The catalog is an out-of-band distribution approval, including digest-bound
// clearance of licensing and sensitive data for every nested file and layer.
type approval struct {
	bundle.Manifest
	Redistributable bool   `json:"redistributable"`
	SensitiveReview string `json:"sensitiveReview"`
}
type option struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Size     int64  `json:"size"`
	bundle.Target
}

func decode(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return ErrInvalid
	}
	return nil
}

func (s *Service) catalog() ([]approval, error) {
	if !filepath.IsAbs(s.keyFile) {
		return nil, ErrUnavailable
	}
	f, e := os.Open(filepath.Join(s.dir, "catalog.json"))
	if e != nil {
		return nil, ErrUnavailable
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, 4<<20+1))
	var entries []approval
	if e != nil || len(raw) > 4<<20 || decode(raw, &entries) != nil || len(entries) > 256 {
		return nil, ErrUnavailable
	}
	ids := map[string]bool{}
	for _, a := range entries {
		if ids[a.ID] {
			return nil, ErrUnavailable
		}
		ids[a.ID] = true
	}
	return entries, nil
}
func (s *Service) scope(ctx context.Context, team, project, action string) error {
	if s == nil || s.db == nil || s.authorize == nil || project == "" || team == "" {
		return tenancy.ErrForbidden
	}
	principal, enabled, e := tenancy.CurrentPrincipal(ctx, s.db)
	if e != nil || (enabled && principal.TenantID != team) || (!enabled && team != "__single__") {
		return tenancy.ErrForbidden
	}
	if e = s.authorize(ctx, project); e != nil || tenancy.Check(ctx, s.db, "project.read", "project", project) != nil {
		return tenancy.ErrForbidden
	}
	if action != "read" {
		return tenancy.Check(ctx, s.db, "offline."+action, "project", project)
	}
	return nil
}

func (s *Service) access(ctx context.Context, m bundle.Manifest, action string) error {
	for _, file := range m.Files {
		if file.Kind() == "" {
			continue
		}
		if s.scope(ctx, m.Team, file.Project, action) != nil || tenancy.Check(ctx, s.db, "run.read", "run", file.Run) != nil ||
			tenancy.Check(ctx, s.db, "artifact.download", "run", file.Run) != nil {
			return tenancy.ErrForbidden
		}
	}
	return nil
}

// Bind every selected artifact to a successful, approved real run. Never infer
// provenance from a trigger's requested ref or from an untrusted download URL.
func (s *Service) source(ctx context.Context, file bundle.File) error {
	var project, run, artifact, kind, ref, metadata, sha string
	var size int64
	column := store.Identifier(store.DialectOf(s.db), "reference")
	err := configstate.Queryer(ctx, s.db).QueryRowContext(ctx, `SELECT p.project_id,p.id,p.resolved_commit_sha,a.id,a.type,a.`+column+`,a.size_bytes,a.metadata_json
 FROM pipeline_runs p JOIN run_artifacts a ON a.run_id=p.id
 WHERE p.id=? AND a.id=? AND p.status='success' AND p.execution_mode='real'
 AND p.resolved_commit_conflict=0
 AND EXISTS (SELECT 1 FROM run_approvals x WHERE x.run_id=p.id AND x.status='approved')
 AND NOT EXISTS (SELECT 1 FROM run_approvals x WHERE x.run_id=p.id AND x.status<>'approved')`, file.Run, file.Artifact).Scan(&project, &run, &sha, &artifact, &kind, &ref, &size, &metadata)
	if err != nil || project != file.Project || run != file.Run || artifact != file.Artifact || sha != file.Commit || kind != file.Kind() {
		return ErrUnavailable
	}
	var meta struct {
		Stub, Stored, Pushed     bool
		Format, Digest, Filename string
	}
	if json.Unmarshal([]byte(metadata), &meta) != nil || meta.Stub || strings.Contains(strings.ToLower(meta.Filename), "dmjdbc") {
		return ErrUnavailable
	}
	if kind == "image" {
		if !meta.Pushed || file.ImageDigest != meta.Digest {
			return ErrUnavailable
		}
	} else if s.artifacts == nil || !meta.Stored || size != file.Size || ref != file.SHA256 || (kind == "jar" && meta.Format != "file") || (kind == "dist" && meta.Format != "tar.gz") {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) available(ctx context.Context, a approval, action string, pub ed25519.PublicKey) (option, error) {
	if !a.Redistributable || a.SensitiveReview != "passed" || a.Validate() != nil || bytes.Equal(a.ReceiptKey, pub) {
		return option{}, ErrUnavailable
	}
	if err := s.access(ctx, a.Manifest, action); err != nil {
		return option{}, err
	}
	var batch *productrelease.Batch
	if a.Batch != "" {
		if s.releases == nil {
			return option{}, ErrUnavailable
		}
		var err error
		batch, err = s.releases.Get(ctx, a.Batch)
		if err != nil || batch.State != "succeeded" {
			return option{}, ErrUnavailable
		}
	}
	apps := 0
	for _, f := range a.Files {
		if f.Kind() != "" {
			if s.source(ctx, f) != nil {
				return option{}, ErrUnavailable
			}
			if batch != nil && (apps >= len(batch.Items) || batch.Items[apps].RunID != f.Run || batch.Items[apps].ApplicationID != f.Project || batch.Plan.Items[apps].CommitSHA != f.Commit) {
				return option{}, ErrUnavailable
			}
			apps++
		}
		if f.Kind() == "jar" || f.Kind() == "dist" {
			if size, e := s.artifacts.Stat(f.SHA256); e != nil || size != f.Size {
				return option{}, ErrUnavailable
			}
		} else {
			info, e := os.Lstat(filepath.Join(s.dir, "assets", f.SHA256))
			if e != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
				return option{}, ErrUnavailable
			}
		}
	}
	if batch != nil && apps != len(batch.Items) {
		return option{}, ErrUnavailable
	}
	raw, _ := json.Marshal(a)
	return option{a.ID, bundle.Hash(append(raw, pub...)), a.Size(), a.Target}, nil
}

func (s *Service) selectPlan(ctx context.Context, team, project, id, action string, pub ed25519.PublicKey) (approval, option, error) {
	entries, e := s.catalog()
	if e != nil {
		return approval{}, option{}, e
	}
	for _, a := range entries {
		if a.Team == team && a.Project == project && a.ID == id {
			o, e := s.available(ctx, a, action, pub)
			return a, o, e
		}
	}
	return approval{}, option{}, ErrUnavailable
}
