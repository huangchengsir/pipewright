package mcp

import (
	"context"
	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"testing"
	"time"
)

func TestDeliveryToolsRespectProjectAndDoNotPermitWrites(t *testing.T) {
	d, _, token := workspaceFixture()
	calls := 0
	d.DeliverySummary = func(ctx context.Context, project, area string) (any, error) {
		if ctx.Value(workspaceTestContext{}) != true || project != token.ProjectIDs[0] {
			return nil, ErrUnavailable
		}
		calls++
		return map[string]any{"area": area}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server := NewServer(d, func(context.Context) (*auth.MCPToken, error) { return token, nil })
	st, ct := sdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := sdk.NewClient(&sdk.Implementation{Name: "delivery-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, area := range []string{"agents", "env", "offline"} {
		name := "delivery_" + area + "_status"
		for i, args := range []map[string]any{{"projectId": token.ProjectIDs[0]}, {"projectId": uuid.NewString()}, {"projectId": token.ProjectIDs[0], "action": "create"}} {
			before := calls
			result, e := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
			if i == 0 {
				if e != nil || result.IsError || calls != before+1 {
					t.Fatalf("read %s: %v", name, e)
				}
			} else if calls != before || e == nil && !result.IsError {
				t.Fatalf("unexpected access %s", name)
			}
		}
	}
}
