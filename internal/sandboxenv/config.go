// Package sandboxenv manages approved, short-lived application stacks. Only
// administrators can configure providers, budgets and immutable artifacts.
package sandboxenv

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	errInvalid     = errors.New("sandbox_invalid")
	errQuota       = errors.New("sandbox_quota")
	errUnavailable = errors.New("sandbox_unavailable")
	errIdentity    = errors.New("sandbox_identity_changed")
	errShared      = errors.New("sandbox_shared")
	errHealth      = errors.New("sandbox_unhealthy")
	errRef         = errors.New("sandbox_ref_missing")
	errArtifact    = errors.New("sandbox_unapproved_commit")
	errUnknown     = errors.New("sandbox_unknown_outcome")
	nameRE         = regexp.MustCompile("^[a-z][a-z0-9-]{0,22}[a-z0-9]$|^[a-z]$")
	idRE           = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$")
	imageRE        = regexp.MustCompile("^[a-z0-9][a-z0-9.-]*(:[0-9]{1,5})?(/[a-z0-9][a-z0-9._-]*)+@sha256:[a-f0-9]{64}$")
	commitRE       = regexp.MustCompile("^[a-f0-9]{40}$")
	refRE          = regexp.MustCompile("^(branch|tag):[a-zA-Z0-9_][a-zA-Z0-9_./-]{0,126}$")
	pathRE         = regexp.MustCompile("^/[A-Za-z0-9._/-]{0,128}$")
)

type Limits struct {
	CPU    int `json:"cpuMillis"`
	Memory int `json:"memoryMiB"`
	Disk   int `json:"diskMiB"`
}

func (l *Limits) add(other Limits) {
	l.CPU += other.CPU
	l.Memory += other.Memory
	l.Disk += other.Disk
}
func (l Limits) fits(cap Limits) bool {
	return l.CPU <= cap.CPU && l.Memory <= cap.Memory && l.Disk <= cap.Disk
}

type Node struct {
	Name    string   `json:"name"`
	Project string   `json:"projectId,omitempty"`
	Ref     string   `json:"ref,omitempty"`
	Image   string   `json:"image"`
	Commit  string   `json:"commit,omitempty"`
	Port    int      `json:"port"`
	Health  string   `json:"health"` // HTTP path or tcp for middleware
	Depends []string `json:"dependsOn,omitempty"`
	Data    string   `json:"dataPath"`
	UID     int      `json:"uid"`
	Limits
}
type Definition struct {
	Node
	Artifacts map[string]string `json:"artifacts,omitempty"`
}
type Template struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Product  string `json:"productId,omitempty"`
	Revision int64  `json:"revision"`
	Provider string `json:"provider"`
	Entry    string `json:"entry"`
	MaxHours int    `json:"maxHours"`
	Services []Node `json:"services"`
}
type Spec struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Product  string       `json:"productId,omitempty"`
	Entry    string       `json:"entry"`
	MaxHours int          `json:"maxHours"`
	Services []Definition `json:"services"`
}
type Target struct {
	Provider string   `json:"provider"`
	Identity string   `json:"identity"` // daemon ID or kube-system UID
	Server   string   `json:"serverId,omitempty"`
	HostKey  string   `json:"hostKey,omitempty"`
	Cluster  *Cluster `json:"cluster,omitempty"`
}
type Scope struct {
	Team         string `json:"team"`
	Project      string `json:"projectId"`
	Target       Target `json:"target"`
	Budget       Limits `json:"budget"`
	MaxInstances int    `json:"maxInstances"`
	Templates    []Spec `json:"templates"`
}
type Config struct {
	Scopes []Scope `json:"scopes"`
}

func digest(value any) string {
	b, _ := json.Marshal(value)
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

func decode(body []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return errInvalid
	}
	return nil
}

func loadConfig(path string) (Config, error) {
	if path == "" {
		return Config{}, nil
	}
	f, e := os.Open(path)
	if e != nil {
		return Config{}, errInvalid
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 2<<20+1))
	var c Config
	if e != nil || len(b) > 2<<20 || decode(b, &c) != nil || len(c.Scopes) == 0 {
		return Config{}, errInvalid
	}
	seen := map[[2]string]bool{}
	for _, s := range c.Scopes {
		key := [2]string{s.Team, s.Project}
		if seen[key] || !idRE.MatchString(s.Team) || !idRE.MatchString(s.Project) || s.MaxInstances < 1 || s.MaxInstances > 100 || !(Limits{10, 16, 1}).fits(s.Budget) || !s.Budget.fits(Limits{1000000, 10000000, 10000000}) || !s.Target.valid() {
			return Config{}, errInvalid
		}
		seen[key] = true
		ids := map[string]bool{}
		for _, m := range s.Templates {
			if ids[m.ID] || !m.valid(s.Project) {
				return Config{}, errInvalid
			}
			ids[m.ID] = true
		}
	}
	return c, nil
}

func (t Target) valid() bool {
	if !idRE.MatchString(t.Identity) {
		return false
	}
	switch t.Provider {
	case "docker":
		return t.Cluster == nil && ((t.Server == "" && t.HostKey == "") || (idRE.MatchString(t.Server) && strings.HasPrefix(t.HostKey, "SHA256:")))
	case "kubernetes":
		return t.Server == "" && t.HostKey == "" && t.Cluster != nil && t.Cluster.valid()
	}
	return false
}

func (s Scope) view(m Spec) Template {
	// 52 bits survive round-trips through JavaScript numbers. The confirmation
	// digest below also binds the entire template and target, without truncation.
	rev, _ := strconv.ParseInt(digest([]any{s.Target, m})[:13], 16, 64)
	t := Template{ID: m.ID, Name: m.Name, Product: m.Product, Entry: m.Entry, Provider: s.Target.Provider, Revision: rev, MaxHours: m.MaxHours}
	for _, n := range m.Services {
		t.Services = append(t.Services, n.Node)
	}
	return t
}

func validRef(ref string) bool {
	return ref == "artifact" || refRE.MatchString(ref) && !strings.Contains(ref, "..") && !strings.Contains(ref, "//") && !strings.HasSuffix(ref, "/")
}

func (m Spec) valid(anchor string) bool {
	if !idRE.MatchString(m.ID) || strings.TrimSpace(m.Name) == "" || len(m.Name) > 160 || m.MaxHours < 1 || m.MaxHours > 720 || len(m.Services) == 0 || len(m.Services) > 16 {
		return false
	}
	projects := map[string]bool{}
	entry := false
	var nodes []Node
	for _, n := range m.Services {
		if !nameRE.MatchString(n.Name) || n.Port < 1 || n.Port > 65535 || n.UID < 1 || n.UID > 65535 || !imageRE.MatchString(n.Image) || len(n.Image) > 300 ||
			!pathRE.MatchString(n.Data) || len(n.Data) < 2 || strings.Contains(n.Data, "..") || strings.Contains(n.Data, "//") ||
			!(n.Health == "tcp" || pathRE.MatchString(n.Health) && !strings.Contains(n.Health, "..") && !strings.Contains(n.Health, "//")) ||
			!n.Limits.fits(Limits{32000, 131072, 131072}) || !(Limits{10, 16, 1}).fits(n.Limits) {
			return false
		}
		if n.Project != "" {
			if !idRE.MatchString(n.Project) || !commitRE.MatchString(n.Commit) || !validRef(n.Ref) {
				return false
			}
			projects[n.Project] = true
			for sha, image := range n.Artifacts {
				if !commitRE.MatchString(sha) || !imageRE.MatchString(image) || len(image) > 300 || sha == n.Commit && image != n.Image {
					return false
				}
			}
		} else if n.Commit != "" || n.Ref != "" || len(n.Artifacts) > 0 {
			return false
		}
		if n.Name == m.Entry && n.Project != "" && n.Health != "tcp" {
			entry = true
		}
		nodes = append(nodes, n.Node)
	}
	_, err := layers(nodes)
	return err == nil && entry && projects[anchor] && (len(projects) == 1 || m.Product != "") && (m.Product == "" || idRE.MatchString(m.Product))
}

// Stages are deterministic. An unknown edge or a cycle cannot become ready.
func layers(nodes []Node) ([][]Node, error) {
	done := map[string]bool{}
	var out [][]Node
	for len(done) < len(nodes) {
		var stage []Node
		for _, n := range nodes {
			if !done[n.Name] && !slices.ContainsFunc(n.Depends, func(d string) bool { return !done[d] }) {
				stage = append(stage, n)
			}
		}
		if len(stage) == 0 {
			return nil, errInvalid
		}
		for _, n := range stage {
			if done[n.Name] {
				return nil, errInvalid
			}
			done[n.Name] = true
		}
		out = append(out, stage)
	}
	return out, nil
}
