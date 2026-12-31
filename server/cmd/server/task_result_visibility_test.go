package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
)

// Task lists carry each run's result and error text. For a run that belongs to
// one person's chat, a task token may show them only when that person asked, or
// when the listing run was started from that chat.
func TestTaskListsKeepChatResultsWithTheirReader(t *testing.T) {
	t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", "")
	ctx := context.Background()
	insert := func(query string, args ...any) string {
		t.Helper()
		var id string
		if err := testPool.QueryRow(ctx, query, args...).Scan(&id); err != nil {
			t.Fatalf("insert: %v", err)
		}
		return id
	}
	person := func(name, role string) string {
		t.Helper()
		id := insert(`INSERT INTO "user" (name, email) VALUES ($1, $1 || '@multica.test') RETURNING id`, "visibility-"+name)
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, id) })
		insert(`INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, $3) RETURNING id`, testWorkspaceID, id, role)
		return id
	}
	member, peer, admin := person("member", "member"), person("peer", "member"), person("admin", "admin")

	runtimeID := insert(`SELECT runtime_id FROM agent WHERE workspace_id = $1 ORDER BY created_at LIMIT 1`, testWorkspaceID)
	agentID := insert(`INSERT INTO agent (workspace_id, name, description, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
		VALUES ($1, 'visibility-agent', '', 'cloud', '{}'::jsonb, $2, 'workspace', 1, $3) RETURNING id`, testWorkspaceID, runtimeID, member)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent WHERE id = $1`, agentID) })
	issueID := insert(`INSERT INTO issue (workspace_id, title, creator_type, creator_id, number) VALUES ($1, 'visibility', 'member', $2, 990463) RETURNING id`, testWorkspaceID, member)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })

	const marker = "chat-only-text"
	chatOf := func(creator string) (string, string) {
		session := insert(`INSERT INTO chat_session (workspace_id, agent_id, creator_id, title) VALUES ($1, $2, $3, 'visibility') RETURNING id`, testWorkspaceID, agentID, creator)
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM chat_session WHERE id = $1`, session) })
		// Linked to the issue as well, so the issue run list includes it.
		task := insert(`INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, issue_id, status, result, error)
			VALUES ($1, $2, $3, $4, 'failed', jsonb_build_object('output', $5::text), $5) RETURNING id`, agentID, runtimeID, session, issueID, marker)
		return session, task
	}

	for _, tc := range []struct {
		name, tokenUser, requester, chatCreator string
		fromThatChat, visible                   bool
	}{
		{"admin asks on a member's token", member, admin, member, false, false},
		{"workspace owner asks on a member's token", member, testUserID, member, false, false},
		{"member asks on the owner's token", testUserID, member, testUserID, false, false},
		{"member asks on another member's token", member, peer, member, false, false},
		{"token owner asks", member, member, member, false, true},
		{"requester reads their own chat", testUserID, member, member, false, true},
		{"no requester, another chat", member, "", member, false, false},
		{"no requester, started from that chat", member, "", member, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, chatTask := chatOf(tc.chatCreator)
			var initiator, fromChat any
			if tc.requester != "" {
				initiator = tc.requester
			}
			if tc.fromThatChat {
				fromChat = session
			}
			runner := insert(`INSERT INTO agent_task_queue (agent_id, runtime_id, status, initiator_user_id, chat_session_id)
				VALUES ($1, $2, 'completed', $3, $4) RETURNING id`, agentID, runtimeID, initiator, fromChat)
			t.Cleanup(func() {
				testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = ANY($1::uuid[])`, []string{runner, chatTask})
			})
			token, err := auth.GenerateAgentTaskToken()
			if err != nil {
				t.Fatalf("generate token: %v", err)
			}
			insert(`INSERT INTO task_token (token_hash, task_id, agent_id, workspace_id, user_id, expires_at)
				VALUES ($1, $2, $3, $4, $5, now() + interval '1 hour') RETURNING id`, auth.HashToken(token), runner, agentID, testWorkspaceID, tc.tokenUser)

			autopilotID := insert(`INSERT INTO autopilot (workspace_id, title, assignee_id, assignee_type, status, execution_mode, created_by_type, created_by_id, delivery_chat_session_id)
				VALUES ($1, 'visibility', $2, 'agent', 'active', 'run_only', 'member', $3, $4) RETURNING id`, testWorkspaceID, agentID, tc.chatCreator, session)
			t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, autopilotID) })
			runID := insert(`INSERT INTO autopilot_run (autopilot_id, source, status, result, failure_reason)
				VALUES ($1, 'manual', 'failed', jsonb_build_object('output', $2::text), $2) RETURNING id`, autopilotID, marker)

			for _, call := range []struct{ method, path, body string }{
				{"GET", "/api/autopilots/" + autopilotID + "/runs", ""},
				{"GET", "/api/autopilots/" + autopilotID + "/runs/" + runID, ""},
				{"GET", "/api/agents/" + agentID + "/tasks", ""},
				{"GET", "/api/issues/" + issueID + "/task-runs", ""},
				{"POST", "/api/scheduling-tasks", `{"task_ids":["` + chatTask + `"]}`},
			} {
				req, err := http.NewRequest(call.method, testServer.URL+call.path, bytes.NewBufferString(call.body))
				if err != nil {
					t.Fatalf("request: %v", err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("send: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				listed := chatTask
				if strings.HasPrefix(call.path, "/api/autopilots/") {
					listed = runID
				}
				if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), listed) {
					t.Fatalf("%s %s: status %d, run not listed", call.method, call.path, resp.StatusCode)
				}
				if got := strings.Contains(string(body), marker); got != tc.visible {
					t.Errorf("%s %s: content visible=%v, want %v", call.method, call.path, got, tc.visible)
				}
			}

			// Cancelling returns the message text, so it follows the same rule.
			pending := insert(`INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status)
				VALUES ($1, $2, $3, 'queued') RETURNING id`, agentID, runtimeID, session)
			t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, pending) })
			req, err := http.NewRequest("POST", testServer.URL+"/api/tasks/"+pending+"/cancel", nil)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			resp.Body.Close()
			want := http.StatusForbidden
			if tc.visible {
				want = http.StatusOK
			}
			if resp.StatusCode != want {
				t.Errorf("cancel: status %d, want %d", resp.StatusCode, want)
			}
		})
	}
}
