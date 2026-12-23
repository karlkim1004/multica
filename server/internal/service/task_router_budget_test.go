package service

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestRouterStartBudgetReached(t *testing.T) {
	tests := []struct {
		name      string
		agentID   string
		used      int64
		wantLimit bool
	}{
		{name: "below limit", agentID: nexaiRouterAgentID, used: 4, wantLimit: false},
		{name: "at limit", agentID: nexaiRouterAgentID, used: 5, wantLimit: true},
		{name: "over limit", agentID: nexaiRouterAgentID, used: 6, wantLimit: true},
		{name: "other agent", agentID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", used: 99, wantLimit: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := routerStartBudgetReached(tt.agentID, tt.used); got != tt.wantLimit {
				t.Fatalf("routerStartBudgetReached(%q, %d) = %v, want %v", tt.agentID, tt.used, got, tt.wantLimit)
			}
		})
	}
}

func TestClaimTaskDefersRouterAfterFiveStartsAcrossTriggers(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		t.Skip("DATABASE_URL is required for the database integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var workspaceID, runtimeID, agentID string
	slug := fmt.Sprintf("nex3900-router-budget-%d", os.Getpid())
	if err := pool.QueryRow(ctx, `INSERT INTO workspace (name, slug) VALUES ('NEX-3900 router budget test', $1) RETURNING id::text`, slug).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider) VALUES ($1, 'NEX-3900 router budget test', 'local', gen_random_uuid()::text) RETURNING id::text`, workspaceID).Scan(&runtimeID); err != nil {
		_, _ = pool.Exec(ctx, `DELETE FROM workspace WHERE id = $1`, workspaceID)
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode, runtime_id) VALUES ($1, 'NEX-3900 router budget test', 'local', $2) RETURNING id::text`, workspaceID, runtimeID).Scan(&agentID); err != nil {
		_, _ = pool.Exec(ctx, `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
		_, _ = pool.Exec(ctx, `DELETE FROM workspace WHERE id = $1`, workspaceID)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM agent_task_queue WHERE agent_id = $1`, agentID)
		_, _ = pool.Exec(ctx, `DELETE FROM agent WHERE id = $1`, agentID)
		_, _ = pool.Exec(ctx, `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
		_, _ = pool.Exec(ctx, `DELETE FROM workspace WHERE id = $1`, workspaceID)
	})
	t.Setenv("MULTICA_NEXAI_ROUTER_AGENT_ID", agentID)

	for i := 0; i < maxNexaiRouterTaskStartsPerHour; i++ {
		if _, err := pool.Exec(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, started_at, completed_at) VALUES ($1, $2, 'completed', 1, now() - interval '20 minutes', now() - interval '19 minutes')`, agentID, runtimeID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority) VALUES ($1, $2, 'queued', 1)`, agentID, runtimeID); err != nil {
		t.Fatal(err)
	}

	taskService := NewTaskService(db.New(pool), pool, nil, nil)
	var agentUUID pgtype.UUID
	if err := agentUUID.Scan(agentID); err != nil {
		t.Fatal(err)
	}
	claimed, err := taskService.ClaimTask(ctx, agentUUID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed != nil {
		t.Fatalf("ClaimTask returned task %s after the hourly router budget was exhausted", claimed.ID)
	}
}
