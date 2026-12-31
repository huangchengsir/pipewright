package agentpool

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/maintenance"
)

type input struct {
	Selection
	Name        string `json:"name"`
	Slots       int    `json:"slots"`
	ID          string `json:"id"`
	Revision    int64  `json:"revision"`
	Fingerprint string `json:"fingerprint"`
	ResetOrphan bool   `json:"resetOrphan"`
}

type Node struct {
	Selection
	ID          string `json:"id"`
	Revision    int64  `json:"revision"`
	Name        string `json:"name"`
	Slots       int    `json:"slots"`
	Busy        int    `json:"busy"`
	State       string `json:"state"`
	Fingerprint string `json:"fingerprint"`
	LastSeen    int64  `json:"lastSeen"`
	ExpiresAt   int64  `json:"expiresAt"`
}

type node struct {
	Node
	CodeHash string `json:"codeHash,omitempty"`
}

type Pairing struct {
	ID        string `json:"id"`
	Code      string `json:"code"`
	ExpiresAt int64  `json:"expiresAt"`
}

type Overview struct {
	Nodes   []Node `json:"nodes"`
	Tasks   []Task `json:"tasks"`
	Enabled bool   `json:"enabled"`
}

func decodeNode(r deliverydb.Record) (node, error) {
	var n node
	if json.Unmarshal(r.Payload, &n) != nil || r.ID != n.ID || !n.valid() {
		return node{}, ErrInvalid
	}
	n.Revision = r.Revision
	if n.Labels == nil {
		n.Labels = []string{}
	}
	return n, nil
}
func (s *Service) nodes(ctx context.Context, team string) ([]node, error) {
	rows, err := s.records.List(ctx, team, nodeArea, "")
	if err != nil {
		return nil, err
	}
	out := make([]node, 0, len(rows))
	for _, r := range rows {
		n, err := decodeNode(r)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}
func (s *Service) getNode(ctx context.Context, team, id string) (node, error) {
	r, err := s.records.Get(ctx, team, nodeArea, "", id)
	if err != nil {
		return node{}, err
	}
	return decodeNode(r)
}
func (s *Service) saveNode(ctx context.Context, team string, n node) (Node, error) {
	r, err := s.records.Put(ctx, team, nodeArea, "", n.ID, n.Revision, n)
	if err != nil {
		return Node{}, err
	}
	n.Revision = r.Revision
	return n.Node, nil
}

func (s *Service) Handle(ctx context.Context, team, project, action string, payload json.RawMessage) (any, error) {
	var in input
	if team == "" || json.Unmarshal(payload, &in) != nil {
		return nil, ErrInvalid
	}
	switch action {
	case "configure", "clear", "status":
		return s.projectAction(ctx, team, project, action, in)
	}
	if project != "" {
		return nil, ErrInvalid
	}
	if !s.enabled && action != "list" && action != "revoke" {
		return nil, ErrDisabled
	}
	switch action {
	case "list":
		return s.overview(ctx, team)
	case "pair":
		if !in.valid() || !nameRE.MatchString(in.Name) || in.Slots < 1 || in.Slots > 16 {
			return nil, ErrInvalid
		}
		code := agentwire.Token()
		n := node{Node: Node{Selection: in.Selection, ID: uuid.NewString(), Name: in.Name, Slots: in.Slots, State: "pairing", ExpiresAt: s.now().Add(10 * time.Minute).Unix()}, CodeHash: agentwire.Digest([]byte(code))}
		if _, err := s.saveNode(ctx, team, n); err != nil {
			return nil, err
		}
		return Pairing{n.ID, n.ID + "." + code, n.ExpiresAt}, nil
	}
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	n, err := s.getNode(ctx, team, in.ID)
	if err != nil {
		return nil, err
	}
	if in.Revision != n.Revision {
		return nil, deliverydb.ErrConflict
	}
	switch {
	case action == "approve" && n.State == "pending" && n.ExpiresAt > s.now().Unix() && in.Fingerprint != "" && in.Fingerprint == n.Fingerprint:
		n.State = "approved"
	case action == "pause" && n.State == "approved":
		n.State = "paused"
	case action == "resume" && n.State == "paused":
		n.State = "approved"
	case action == "revoke" && n.State != "revoked":
		n.State = "revoked"
		n.CodeHash = ""
		n.Fingerprint = ""
	default:
		return nil, ErrInvalid
	}
	return s.saveNode(ctx, team, n)
}

func (s *Service) overview(ctx context.Context, team string) (Overview, error) {
	out := Overview{Enabled: s.enabled, Nodes: []Node{}, Tasks: []Task{}}
	nodes, err := s.nodes(ctx, team)
	if err != nil {
		return out, err
	}
	tasks, err := s.records.List(ctx, team, taskArea, "")
	if err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range nodes {
		t := s.seen[n.ID]
		if !t.IsZero() {
			n.LastSeen = t.Unix()
		}
		n.Busy = s.busy(n.ID)
		switch n.State {
		case "pairing", "pending":
			if n.ExpiresAt <= s.now().Unix() {
				n.State = "expired"
			}
		case "approved":
			n.State = "online"
			if s.now().Sub(t) > offlineAfter {
				n.State = "offline"
			}
			if !n.runnable() {
				n.State = "unsupported"
			}
		}
		out.Nodes = append(out.Nodes, n.Node)
	}
	for _, r := range tasks {
		var task Task
		if json.Unmarshal(r.Payload, &task) != nil {
			return out, ErrInvalid
		}
		if d := s.active[r.ID]; d != nil {
			task = d.Task
		} else if !task.terminal() {
			if task.State == "queued" {
				task.State = "canceled"
			} else {
				task.State = "unknown"
			}
			task.Reason = "controller_restart"
		}
		out.Tasks = append(out.Tasks, task)
	}
	slices.SortFunc(out.Tasks, func(a, b Task) int { return int(b.Created - a.Created) })
	return out, nil
}

// The short-lived enrollment code and device bearer are used only in
// Authorization headers. The control plane stores only their digests.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != "POST" || !s.enabled || r.Header.Get("Cookie") != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, key, _ := strings.Cut(auth, ".")
	if !ok || len(id) != 36 || len(key) != 64 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	ctx := r.Context()
	var team string
	if s.db.QueryRowContext(ctx, `SELECT team_id FROM delivery_records WHERE record_id=? AND area=?`, id, nodeArea).Scan(&team) != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	n, err := s.getNode(ctx, team, id)
	if err != nil || n.State == "revoked" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	digest := agentwire.Digest([]byte(key))
	enroll := n.State == "pairing"
	expected := n.Fingerprint
	if enroll {
		expected = n.CodeHash
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(digest)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req agentwire.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, agentwire.MaxMessage))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(&struct{}{}) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	result, status := s.authorizedMessage(ctx, team, n, req)
	if status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Service) authorizedMessage(ctx context.Context, team string, n node, req agentwire.Request) (agentwire.Response, int) {
	// Reading a bounded body can still outlive a revoke, rotation or approval.
	// Recheck the credential after reading it and fence the resulting action.
	if req.Action == "rotate" || n.State == "pairing" {
		s.identityMu.Lock()
		defer s.identityMu.Unlock()
	} else {
		s.identityMu.RLock()
		defer s.identityMu.RUnlock()
	}
	fresh, err := s.getNode(ctx, team, n.ID)
	if err != nil || fresh.State == "revoked" || fresh.CodeHash != n.CodeHash || fresh.Fingerprint != n.Fingerprint {
		return agentwire.Response{}, http.StatusUnauthorized
	}
	n = fresh
	if n.State == "pairing" || req.Action == "rotate" || req.Action == "start" {
		leave, err := maintenance.Enter(ctx, s.db, "agent_admission")
		if err != nil {
			return agentwire.Response{}, http.StatusServiceUnavailable
		}
		defer leave()
	}
	result, err := s.message(ctx, team, n, req)
	if err != nil {
		return agentwire.Response{}, http.StatusConflict
	}
	return result, http.StatusOK
}

func (s *Service) message(ctx context.Context, team string, n node, req agentwire.Request) (agentwire.Response, error) {
	var out agentwire.Response
	if n.State == "pairing" || req.Action == "rotate" {
		if req.Action == "rotate" {
			s.mu.Lock()
			busy := s.busy(n.ID) > 0
			s.mu.Unlock()
			if (n.State != "approved" && n.State != "paused") || n.Platform != req.Platform || busy || req.Fingerprint == n.Fingerprint {
				return out, ErrInvalid
			}
		}
		if n.State == "pairing" && (req.Action != "enroll" || req.Platform != n.Platform || s.now().Unix() >= n.ExpiresAt) {
			return out, ErrInvalid
		}
		if _, err := hex.DecodeString(req.Fingerprint); err != nil || len(req.Fingerprint) != 64 {
			return out, ErrInvalid
		}
		n.Fingerprint = req.Fingerprint
		n.CodeHash = ""
		n.State = "pending"
		n.ExpiresAt = s.now().Add(10 * time.Minute).Unix()
		if _, err := s.saveNode(ctx, team, n); err != nil {
			return out, err
		}
	}
	out.State = n.State
	out.Slots = n.Slots
	if n.State == "pending" {
		if s.now().Unix() >= n.ExpiresAt {
			return out, ErrInvalid
		}
		return out, nil
	}
	if n.State != "approved" && n.State != "paused" {
		return out, ErrInvalid
	}
	if !n.runnable() {
		out.State = "unsupported"
		return out, nil
	}
	return s.contact(ctx, team, n, req, out)
}
