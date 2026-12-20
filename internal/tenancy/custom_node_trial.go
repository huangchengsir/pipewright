package tenancy

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/huangchengsir/pipewright/internal/configstate"
)

// ReusableTrialEnvironment uses the server's trusted test designation in
// tenant mode. Legacy installations only expose their conventionally named
// test environments and have no authorization environment ID.
func ReusableTrialEnvironment(ctx context.Context, db *sql.DB, project, name string) (string, error) {
	q := configstate.Queryer(ctx, db)
	enabled, err := modeEnabled(ctx, q)
	if err != nil {
		return "", err
	}
	if !enabled {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "test", "testing", "qa", "测试", "测试环境":
			return "", nil
		default:
			return "", ErrForbidden
		}
	}
	_, actor, err := authorityForRequest(ctx, db)
	if err != nil {
		return "", err
	}
	if actor.serviceRunID == "" {
		if err := CheckEnvironmentName(ctx, db, "environment.read", project, name); err != nil {
			return "", err
		}
	}
	var id, purpose string
	err = q.QueryRowContext(ctx, `SELECT id,purpose FROM access_environments WHERE tenant_id=? AND project_id=? AND name=?`, actor.teamID, project, name).Scan(&id, &purpose)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && purpose != "test") {
		return "", ErrForbidden
	}
	return id, err
}
