package trigger

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
)

const (
	HeaderGitHubEvent     = "X-GitHub-Event"
	HeaderGitHubSignature = "X-Hub-Signature-256"
)

var githubRepoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type gitHubRepository struct {
	FullName string `json:"full_name"`
}

type gitHubPayload struct {
	Repository gitHubRepository `json:"repository"`
	Ref        string           `json:"ref"`
	After      string           `json:"after"`
	Deleted    bool             `json:"deleted"`
	Commits    []pushCommit     `json:"commits"`
	Action     string           `json:"action"`
	Pull       struct {
		Head struct {
			Ref        string           `json:"ref"`
			SHA        string           `json:"sha"`
			Repository gitHubRepository `json:"repo"`
		} `json:"head"`
	} `json:"pull_request"`
}

// GitHubRepositoryName identifies a GitHub.com project without using URL
// information supplied by an incoming delivery.
func GitHubRepositoryName(repo string) string {
	if rest, ok := strings.CutPrefix(repo, "git@github.com:"); ok {
		repo = "ssh://git@github.com/" + rest
	}
	uri, err := url.Parse(repo)
	if err != nil || !strings.EqualFold(uri.Hostname(), "github.com") || uri.RawQuery != "" || uri.Fragment != "" {
		return ""
	}
	port := uri.Port()
	switch uri.Scheme {
	case "https":
		if uri.User != nil || (port != "" && port != "443") {
			return ""
		}
	case "ssh":
		if uri.User == nil || uri.User.String() != "git" || (port != "" && port != "22") {
			return ""
		}
	default:
		return ""
	}
	name := strings.TrimSuffix(strings.Trim(uri.Path, "/"), ".git")
	if !githubRepoName.MatchString(name) {
		return ""
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." {
			return ""
		}
	}
	return name
}

func validGitHubSHA(sha string) bool {
	if len(sha) != 40 || strings.Trim(sha, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

func (p gitHubPayload) event(event string, enabled Events) (parsedPayload, bool, bool) {
	switch event {
	case "push":
		if p.Deleted || !validGitHubSHA(p.After) || plumbing.ReferenceName(p.Ref).Validate() != nil {
			break
		}
		if ref, ok := strings.CutPrefix(p.Ref, "refs/heads/"); ok {
			return parsedPayload{Branch: ref, Commit: p.After, ChangedFiles: changedFiles(p.Commits)}, enabled.Push, true
		}
		if ref, ok := strings.CutPrefix(p.Ref, "refs/tags/"); ok {
			return parsedPayload{Branch: ref, Commit: p.After}, enabled.Tag, true
		}
	case "pull_request":
		head := p.Pull.Head
		if (p.Action == "opened" || p.Action == "reopened" || p.Action == "synchronize") &&
			strings.EqualFold(head.Repository.FullName, p.Repository.FullName) && head.Ref != "" &&
			plumbing.ReferenceName("refs/heads/"+head.Ref).Validate() == nil && validGitHubSHA(head.SHA) {
			return parsedPayload{Branch: head.Ref, Commit: head.SHA}, enabled.PullRequest, true
		}
	}
	return parsedPayload{}, false, false
}

// HandleGitHub verifies GitHub's raw-body signature before interpreting any
// payload. Only events for the GitHub repository already configured on the
// project can enter the existing trigger and authorization pipeline.
func (rc *Receiver) HandleGitHub(ctx context.Context, token, event, signature string, body []byte) (*Result, error) {
	cfg, secret, err := rc.loadForVerify(ctx, token)
	if err != nil {
		return nil, err
	}
	defer zero(secret)
	encoded, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(encoded) != hex.EncodedLen(sha256.Size) || len(secret) == 0 {
		return nil, ErrUnauthorized
	}
	provided, err := hex.DecodeString(encoded)
	if err != nil {
		return nil, ErrUnauthorized
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return nil, ErrUnauthorized
	}

	var payload gitHubPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return &Result{Ignored: IgnoredEventNotSubscribed}, nil
	}
	var repositoryURL string
	if err := rc.db.QueryRowContext(ctx, "SELECT repo_url FROM projects WHERE id=?", cfg.ProjectID).Scan(&repositoryURL); err != nil {
		return nil, err
	}
	if name := GitHubRepositoryName(repositoryURL); name == "" || !strings.EqualFold(name, payload.Repository.FullName) {
		return nil, ErrUnauthorized
	}
	parsed, subscribed, eligible := payload.event(event, cfg.Events)
	if !eligible {
		return &Result{Ignored: IgnoredEventNotSubscribed}, nil
	}
	// GitHub's signature covers the body, not the delivery ID header.
	// Identical signed bodies must not create another run with a new header.
	digest := sha256.Sum256(body)
	key := "github:" + hex.EncodeToString(digest[:])
	return rc.dispatch(ctx, cfg, event, parsed, key, "github", subscribed)
}
