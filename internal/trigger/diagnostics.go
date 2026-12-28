package trigger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

// Diagnostics is deliberately separate from credential provisioning and dispatch.
type Diagnostics interface {
	Deliveries(context.Context, string, int) (DeliveryPage, error)
	SimulatePush(context.Context, string, PushInput) (RuleResult, error)
}
type DeliveryRecord struct {
	Event     string `json:"event"`
	Branch    string `json:"branch"`
	Commit    string `json:"commit"`
	Outcome   string `json:"outcome"`
	CreatedAt string `json:"createdAt"`
	RunID     string `json:"runId,omitempty"`
}
type DeliveryPage struct {
	Items []DeliveryRecord `json:"items"`
	More  bool             `json:"more"`
}
type PushInput struct {
	Branch string   `json:"branch"`
	Files  []string `json:"files"`
}
type RuleResult struct {
	Outcome   string `json:"outcome"`
	Pattern   string `json:"pattern,omitempty"`
	PathCheck string `json:"pathCheck"`
}

var ErrInvalidPreview = errors.New("trigger: invalid preview input")

// Use the very same first-match and missing-file behavior for delivery and preview.
// No signatures, claim, deployment authorization or execution in this evaluator.
func evaluateRules(cfg *Config, subscribed bool, parsed parsedPayload) (BranchMapping, RuleResult) {
	result := RuleResult{Outcome: IgnoredEventNotSubscribed, PathCheck: "not_reached"}
	if !subscribed {
		return BranchMapping{}, result
	}
	mapping, ok := matchBranch(parsed.Branch, cfg.BranchMappings)
	if !ok {
		result.Outcome = IgnoredUnmatchedIgnored
		if cfg.UnmatchedPolicy == PolicyRecord {
			result.Outcome = IgnoredUnmatchedRecorded
		}
		return BranchMapping{}, result
	}
	result.Pattern = mapping.BranchPattern
	result.Outcome = OutcomeAccepted
	switch {
	case len(cfg.PathFilters) == 0:
		result.PathCheck = "disabled"
	case len(parsed.ChangedFiles) == 0:
		result.PathCheck = "unavailable"
	case !matchPathFilters(cfg.PathFilters, parsed.ChangedFiles):
		result.PathCheck = "miss"
		result.Outcome = IgnoredPathNoMatch
	default:
		result.PathCheck = "match"
	}
	return mapping, result
}

func (s *service) SimulatePush(ctx context.Context, projectID string, input PushInput) (RuleResult, error) {
	var result RuleResult
	input.Branch = strings.TrimSpace(input.Branch)
	if input.Branch == "" || len(input.Branch) > 255 || strings.IndexFunc(input.Branch, unicode.IsControl) >= 0 || len(input.Files) > 100 {
		return result, ErrInvalidPreview
	}
	for _, f := range input.Files {
		if strings.TrimSpace(f) == "" || len(f) > 512 || strings.IndexFunc(f, unicode.IsControl) >= 0 {
			return result, ErrInvalidPreview
		}
	}
	err := configstate.WithReadTxContext(ctx, s.db, func(ctx context.Context, q configstate.DBTX) error {
		if err := tenancy.Check(ctx, s.db, "pipeline.read", "project", projectID); err != nil {
			return err
		}
		var events, mappings, filters string
		var cfg Config
		err := q.QueryRowContext(ctx, "SELECT events_json,branch_mappings_json,path_filters_json,unmatched_policy FROM pipeline_triggers WHERE project_id=?", projectID).Scan(&events, &mappings, &filters, &cfg.UnmatchedPolicy)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		for _, entry := range []struct {
			raw  string
			dest any
		}{{events, &cfg.Events}, {mappings, &cfg.BranchMappings}, {filters, &cfg.PathFilters}} {
			if strings.TrimSpace(entry.raw) != "" {
				if err = json.Unmarshal([]byte(entry.raw), entry.dest); err != nil {
					return err
				}
			}
		}
		_, result = evaluateRules(&cfg, cfg.Events.Push, parsedPayload{Branch: input.Branch, ChangedFiles: input.Files})
		return nil
	})
	return result, err
}

func (s *service) Deliveries(ctx context.Context, projectID string, page int) (DeliveryPage, error) {
	out := DeliveryPage{Items: []DeliveryRecord{}}
	if page < 1 || page > 100000 {
		return out, ErrInvalidPreview
	}
	const size = 10
	err := configstate.WithReadTxContext(ctx, s.db, func(ctx context.Context, q configstate.DBTX) error {
		if err := tenancy.Check(ctx, s.db, "pipeline.read", "project", projectID); err != nil {
			return err
		}
		pred, err := tenancy.QueryPredicate(ctx, s.db, "run.read", "pr.id")
		if err != nil {
			return err
		}
		suffix, args := store.Page(store.DialectOf(s.db), size+1, (page-1)*size)
		params := append([]any{projectID}, pred.Args...)
		rows, err := q.QueryContext(ctx, `SELECT d.event,d.branch,d.commit_sha,d.outcome,d.created_at,d.run_id
 FROM webhook_deliveries d WHERE d.project_id=? AND
 (d.run_id='' OR EXISTS (SELECT 1 FROM pipeline_runs pr WHERE pr.id=d.run_id AND pr.project_id=d.project_id AND (`+pred.SQL+`)))
 ORDER BY d.created_at DESC,d.id DESC`+suffix, append(params, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Items) == size {
				out.More = true
				break
			}
			var item DeliveryRecord
			if err = rows.Scan(&item.Event, &item.Branch, &item.Commit, &item.Outcome, &item.CreatedAt, &item.RunID); err != nil {
				return err
			}
			switch item.Event {
			case eventPush, eventRelease, eventTag, eventMergeRequest, "push", "pull_request":
			default:
				item.Event = "other"
			}
			if !validGitHubSHA(item.Commit) {
				item.Commit = ""
			}
			if len(item.Branch) > 255 || strings.IndexFunc(item.Branch, unicode.IsControl) >= 0 {
				item.Branch = ""
			}
			out.Items = append(out.Items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return DeliveryPage{}, err
	}
	return out, nil
}
