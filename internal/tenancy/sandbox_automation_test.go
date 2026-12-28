package tenancy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/configstate"
)

func TestSandboxAutomationOnlyReadsApprovedProject(t *testing.T) {
	_, r, actor := accountFixture(t)
	bg := context.Background()
	team, e := r.CreateTeam(bg, "Sandbox")
	if e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{"shop", "other"} {
		if _, e = r.db.Exec("INSERT INTO access_ownership(resource_kind,resource_id,tenant_id,owner_id,project_id) VALUES('project',?,?,?,?)", id, team, actor.UserID, id); e != nil {
			t.Fatal(e)
		}
	}
	hash := strings.Repeat("a", 64)
	e = configstate.WithWriteTxContext(WithActor(bg, actor, team), r.db, func(tx context.Context, _ configstate.DBTX) error {
		return ApproveAutomation(tx, r.db, "sandbox", "instance", "shop", hash, []AutomationPermission{{Action: "project.read", ResourceID: "shop"}})
	})
	if e != nil {
		t.Fatal(e)
	}
	current := hash
	contextFor := func(instance string) (context.Context, error) {
		return AutomationContext(bg, r.db, "sandbox", instance, hash, func(context.Context, configstate.DBTX) (string, error) { return current, nil })
	}
	if _, e = contextFor("other"); !errors.Is(e, ErrForbidden) {
		t.Fatal(e)
	}
	ctx, e := contextFor("instance")
	if e != nil {
		t.Fatal(e)
	}
	if e = Check(ctx, r.db, "project.read", "project", "shop"); e != nil {
		t.Fatal(e)
	}
	if e = Check(ctx, r.db, "project.read", "project", "other"); !errors.Is(e, ErrForbidden) {
		t.Fatal("read other", e)
	}
	if e = Check(ctx, r.db, "sandbox.cleanup", "project", "shop"); !errors.Is(e, ErrForbidden) {
		t.Fatal("unapproved cleanup", e)
	}
	current = strings.Repeat("b", 64)
	if e = VerifyExecution(ctx); !errors.Is(e, ErrForbidden) {
		t.Fatal("stale automation", e)
	}
}
