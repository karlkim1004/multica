package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
)

type daemonGateFixture struct {
	runtimeID, daemonID, agentID, issueID string
	taskID, chatTaskID, sessionID, runID  string
}

func gateScan(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out string
	if err := testPool.QueryRow(context.Background(), query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", strings.Join(strings.Fields(query), " "), err)
	}
	return out
}

func gateUser(t *testing.T, role string) (string, string) {
	t.Helper()
	email := "daemon-gate-" + role + "-" + uuid.NewString() + "@multica.test"
	id := gateScan(t, `INSERT INTO "user" (name, email) VALUES ('Daemon Gate', $1) RETURNING id`, email)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id=$1`, id) })
	gateScan(t, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, $3) RETURNING id`, testWorkspaceID, id, role)
	token, err := generateTestJWT(id, email, "Daemon Gate")
	if err != nil {
		t.Fatal(err)
	}
	return id, token
}

func newDaemonGateFixture(t *testing.T) daemonGateFixture {
	t.Helper()
	f := daemonGateFixture{daemonID: "gate-" + uuid.NewString()}
	f.runtimeID = gateScan(t, `INSERT INTO agent_runtime (workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, last_seen_at, owner_id)
		VALUES ($1, $2, 'Gate Runtime', 'local', 'claude', 'online', '', '{}'::jsonb, now(), $3) RETURNING id`, testWorkspaceID, f.daemonID, testUserID)
	f.agentID = gateScan(t, `INSERT INTO agent (workspace_id, name, description, instructions, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
		VALUES ($1, $2, '', 'GATE-SENTINEL', 'local', '{}'::jsonb, $3, 'private', 1, $4) RETURNING id`, testWorkspaceID, "Gate Agent "+uuid.NewString(), f.runtimeID, testUserID)
	f.issueID = gateScan(t, `INSERT INTO issue (workspace_id, title, status, priority, creator_type, creator_id, number)
		VALUES ($1, 'Gate issue', 'todo', 'none', 'member', $2, (SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$1)) RETURNING id`, testWorkspaceID, testUserID)
	f.taskID = gateScan(t, `INSERT INTO agent_task_queue (agent_id, issue_id, runtime_id, status) VALUES ($1, $2, $3, 'queued') RETURNING id`, f.agentID, f.issueID, f.runtimeID)
	f.sessionID = gateScan(t, `INSERT INTO chat_session (workspace_id, agent_id, creator_id, title) VALUES ($1, $2, $3, 'Gate chat') RETURNING id`, testWorkspaceID, f.agentID, testUserID)
	f.chatTaskID = gateScan(t, `INSERT INTO agent_task_queue (agent_id, chat_session_id, runtime_id, status) VALUES ($1, $2, $3, 'running') RETURNING id`, f.agentID, f.sessionID, f.runtimeID)
	autopilotID := gateScan(t, `INSERT INTO autopilot (workspace_id, title, assignee_id, created_by_type, created_by_id, execution_mode) VALUES ($1, 'Gate', $2, 'member', $3, 'create_issue') RETURNING id`, testWorkspaceID, f.agentID, testUserID)
	f.runID = gateScan(t, `INSERT INTO autopilot_run (autopilot_id, source, status) VALUES ($1, 'manual', 'completed') RETURNING id`, autopilotID)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = testPool.Exec(ctx, `DELETE FROM autopilot WHERE id=$1`, autopilotID)
		_, _ = testPool.Exec(ctx, `DELETE FROM issue WHERE id=$1`, f.issueID)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent WHERE id=$1`, f.agentID)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE id=$1`, f.runtimeID)
	})
	return f
}

// state captures everything a daemon call could change about the fixture.
func (f daemonGateFixture) state(t *testing.T) string {
	t.Helper()
	return gateScan(t, `SELECT concat_ws('|',
		(SELECT concat_ws(',', owner_id, status, daemon_id) FROM agent_runtime WHERE id=$1),
		(SELECT runtime_id::text FROM agent WHERE id=$2),
		(SELECT string_agg(concat_ws(',', id, status, runtime_id, session_id), ';' ORDER BY id) FROM agent_task_queue WHERE agent_id=$2),
		(SELECT count(*) FROM agent_runtime WHERE workspace_id=$3))`, f.runtimeID, f.agentID, testWorkspaceID)
}

func gateCall(t *testing.T, token, method, path string, body any, headers map[string]string) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(method, testServer.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func (f daemonGateFixture) registerBody(daemonID string, legacy ...string) map[string]any {
	return map[string]any{
		"workspace_id": testWorkspaceID, "daemon_id": daemonID, "legacy_daemon_ids": legacy, "device_name": "gate",
		"runtimes": []map[string]any{{"name": "gate", "type": "claude", "version": "1", "status": "online"}},
	}
}

// TestDaemonRoutesRejectPlainMembers walks the real router, so a daemon route
// added later is covered without editing this test.
func TestDaemonRoutesRejectPlainMembers(t *testing.T) {
	f := newDaemonGateFixture(t)
	_, token := gateUser(t, "member")
	hub := realtime.NewHub()
	routes, ok := NewRouter(testPool, hub, events.New(), analytics.NoopClient{}, nil).(chi.Routes)
	if !ok {
		t.Fatal("router does not expose its routes")
	}
	replace := strings.NewReplacer(
		"{runtimeId}", f.runtimeID, "{taskId}", f.taskID, "{issueId}", f.issueID, "{sessionId}", f.sessionID,
		"{runId}", f.runID, "{workspaceId}", testWorkspaceID, "{updateId}", uuid.NewString(), "{requestId}", uuid.NewString())
	bodies := map[string]any{
		"/api/daemon/register":                f.registerBody("gate-member-"+uuid.NewString(), f.daemonID),
		"/api/daemon/tasks/{taskId}/messages": map[string]any{"messages": []map[string]any{{"seq": 1, "type": "text", "content": "x"}}},
		"/api/daemon/heartbeat":               map[string]any{"runtime_id": f.runtimeID},
		"/api/daemon/deregister":              map[string]any{"runtime_ids": []string{f.runtimeID}},
		"/api/daemon/provision-owner":         map[string]any{"workspace_id": testWorkspaceID, "daemon_id": uuid.NewString()},
	}
	seen := 0
	err := chi.Walk(routes, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(pattern, "/api/daemon/") {
			return nil
		}
		seen++
		path := replace.Replace(pattern)
		if strings.Contains(path, "{") {
			t.Errorf("%s %s has a parameter this test cannot fill", method, pattern)
			return nil
		}
		if pattern == "/api/daemon/ws" {
			path += "?runtime_ids=" + f.runtimeID
		}
		before := f.state(t)
		body, ok := bodies[pattern]
		if !ok {
			body = map[string]any{}
		}
		code, out := gateCall(t, token, method, path, body, nil)
		// deregister skips runtimes the caller may not touch and answers 200;
		// the unchanged state below is what matters there.
		if pattern == "/api/daemon/deregister" {
			if code != http.StatusOK {
				t.Errorf("%s %s: got %d", method, pattern, code)
			}
		} else if code != http.StatusForbidden {
			t.Errorf("%s %s: want 403, got %d %.120s", method, pattern, code, out)
		}
		if after := f.state(t); after != before {
			t.Errorf("%s %s changed state\nbefore %s\nafter  %s", method, pattern, before, after)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 30 {
		t.Fatalf("only %d daemon routes walked", seen)
	}
}

func TestDaemonRoutesStillServeAdmins(t *testing.T) {
	f := newDaemonGateFixture(t)
	_, token := gateUser(t, "admin")
	for path, body := range map[string]any{
		"/api/daemon/heartbeat":                                map[string]any{"runtime_id": f.runtimeID},
		"/api/daemon/runtimes/" + f.runtimeID + "/tasks/claim": map[string]any{},
	} {
		if code, out := gateCall(t, token, http.MethodPost, path, body, nil); code != http.StatusOK {
			t.Errorf("POST %s: want 200, got %d %.200s", path, code, out)
		}
	}
	code, out := gateCall(t, token, http.MethodPost, "/api/daemon/register", f.registerBody("gate-admin-"+uuid.NewString(), f.daemonID), nil)
	if code != http.StatusOK {
		t.Fatalf("admin register: got %d %.200s", code, out)
	}
	moved := gateScan(t, `SELECT runtime_id FROM agent WHERE id=$1`, f.agentID)
	if moved == f.runtimeID {
		t.Fatal("legacy daemon merge no longer moves agents for an admin")
	}
	_, _ = testPool.Exec(context.Background(), `UPDATE agent_runtime SET owner_id=$1 WHERE id=$2`, testUserID, moved)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id=$1`, moved) })
}

func TestPlainMemberCannotReachOtherMembersChatTaskOrRuntime(t *testing.T) {
	f := newDaemonGateFixture(t)
	_, token := gateUser(t, "member")
	_, adminToken := gateUser(t, "admin")
	for _, suffix := range []string{"/messages", "/usage"} {
		for name, tok := range map[string]string{"member": token, "admin": adminToken} {
			if code, _ := gateCall(t, tok, http.MethodGet, "/api/tasks/"+f.chatTaskID+suffix, nil, nil); code != http.StatusForbidden {
				t.Errorf("%s chat task %s: want 403, got %d", name, suffix, code)
			}
		}
		if code, _ := gateCall(t, testToken, http.MethodGet, "/api/tasks/"+f.chatTaskID+suffix, nil, nil); code != http.StatusOK {
			t.Errorf("chat creator %s: want 200, got %d", suffix, code)
		}
		if code, _ := gateCall(t, token, http.MethodGet, "/api/tasks/"+f.taskID+suffix, nil, nil); code != http.StatusOK {
			t.Errorf("member issue task %s must stay readable, got %d", suffix, code)
		}
	}
	body := map[string]any{"target_version": "9.9.9"}
	if code, _ := gateCall(t, token, http.MethodPost, "/api/runtimes/"+f.runtimeID+"/update", body, nil); code != http.StatusForbidden {
		t.Errorf("member runtime update: want 403, got %d", code)
	}
	if code, _ := gateCall(t, testToken, http.MethodPost, "/api/runtimes/"+f.runtimeID+"/update", body, nil); code != http.StatusOK {
		t.Errorf("owner runtime update: want 200, got %d", code)
	}
}

func TestPlainMemberCannotAssertAgentIdentityByHeader(t *testing.T) {
	f := newDaemonGateFixture(t)
	_, token := gateUser(t, "member")
	headers := map[string]string{"X-Agent-ID": f.agentID, "X-Task-ID": f.taskID, "X-Actor-Source": "task_token"}
	if code, out := gateCall(t, token, http.MethodGet, "/api/agents/", nil, headers); code != http.StatusOK || strings.Contains(out, "GATE-SENTINEL") {
		t.Errorf("agent list: code %d, leaked=%v", code, strings.Contains(out, "GATE-SENTINEL"))
	}
	if code, _ := gateCall(t, token, http.MethodGet, "/api/agents/"+f.agentID, nil, headers); code != http.StatusForbidden {
		t.Errorf("private agent: want 403, got %d", code)
	}
}
