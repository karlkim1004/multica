package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Reading another task's messages with a task token, by requester and token owner.
func TestTaskTokenTranscriptAccess(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	privateAgent, agentOwner, plainMember := privateAgentTestFixture(t)
	publicAgent := createHandlerTestAgent(t, "transcript-public-agent", nil)
	runtimeID := handlerTestRuntimeID(t)
	if _, err := testPool.Exec(ctx, `UPDATE agent SET visibility = 'workspace' WHERE id = $1`, publicAgent); err != nil {
		t.Fatalf("make agent workspace-visible: %v", err)
	}

	insert := func(query string, args ...any) string {
		t.Helper()
		var id string
		if err := testPool.QueryRow(ctx, query, args...).Scan(&id); err != nil {
			t.Fatalf("insert: %v", err)
		}
		return id
	}
	session := insert(`INSERT INTO chat_session (workspace_id, agent_id, creator_id, title) VALUES ($1,$2,$3,'transcript') RETURNING id`,
		testWorkspaceID, publicAgent, testUserID)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM chat_session WHERE id = $1`, session) })
	issue := insert(`INSERT INTO issue (workspace_id, title, creator_type, creator_id, number) VALUES ($1,'transcript','member',$2, 990461) RETURNING id`,
		testWorkspaceID, testUserID)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issue) })
	chatTask := insert(`INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status) VALUES ($1,$2,$3,'completed') RETURNING id`,
		publicAgent, runtimeID, session)
	privateTask := insert(`INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status) VALUES ($1,$2,$3,'completed') RETURNING id`,
		privateAgent, runtimeID, issue)
	publicTask := insert(`INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status) VALUES ($1,$2,$3,'cancelled') RETURNING id`,
		publicAgent, runtimeID, issue)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = ANY($1::uuid[])`, []string{chatTask, privateTask, publicTask})
	})

	for _, enforce := range []bool{true, false} {
		if enforce {
			t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", "")
		} else {
			t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", "true")
		}
		for _, tc := range []struct {
			name, owner, requester, chatSession, task string
			want                                      int
		}{
			{"public issue task, no requester", testUserID, "", "", publicTask, 200},
			{"public issue task, plain member", plainMember, plainMember, "", publicTask, 200},
			{"private agent, owner asks", testUserID, testUserID, "", privateTask, 200},
			{"private agent, agent owner asks", agentOwner, agentOwner, "", privateTask, 200},
			{"private agent, no requester", testUserID, "", "", privateTask, 403},
			{"private agent, plain member asks on owner token", testUserID, plainMember, "", privateTask, 403},
			{"private agent, plain member token", plainMember, testUserID, "", privateTask, 403},
			{"chat, its creator asks", testUserID, testUserID, "", chatTask, 200},
			{"chat, started from it", testUserID, "", session, chatTask, 200},
			{"chat, automation on creator token", testUserID, "", "", chatTask, 403},
			{"chat, another person asks on creator token", testUserID, plainMember, "", chatTask, 403},
			{"chat, creator asks on another token", plainMember, testUserID, "", chatTask, 403},
		} {
			// The same narrowing Auth applies to X-User-ID.
			principal := tc.owner
			if enforce && tc.requester == plainMember {
				principal = plainMember
			}
			if enforce && tc.owner == plainMember {
				principal = plainMember
			}
			req := newRequestAs(principal, "GET", "/api/tasks/"+tc.task+"/messages", nil)
			req.Header.Set("X-Actor-Source", "task_token")
			req.Header.Set("X-Agent-ID", publicAgent)
			req = req.WithContext(middleware.WithTaskTokenScope(req.Context(), middleware.TaskTokenScope{
				TaskID: "00000000-0000-4000-8000-000000000001", AgentID: publicAgent, WorkspaceID: testWorkspaceID,
				CredentialUserID: tc.owner, InitiatorUserID: tc.requester, ChatSessionID: tc.chatSession,
			}))
			req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, transcriptMember(t, principal)))
			w := httptest.NewRecorder()
			testHandler.ListTaskMessagesByUser(w, withURLParam(req, "taskId", tc.task))
			want := tc.want
			// Audit-only logs instead of refusing, unless the task acts for someone else.
			if !enforce && (tc.requester == "" || tc.requester == tc.owner) {
				want = http.StatusOK
			}
			if w.Code != want {
				t.Errorf("enforce=%v %s: got %d, want %d: %s", enforce, tc.name, w.Code, want, w.Body.String())
			}
		}
	}
}

func transcriptMember(t *testing.T, userID string) db.Member {
	t.Helper()
	member, err := testHandler.getWorkspaceMember(context.Background(), userID, testWorkspaceID)
	if err != nil {
		t.Fatalf("load member: %v", err)
	}
	return member
}

// A task token may edit what its own agent wrote, not what others wrote.
func TestTaskTokenCommentEditOwnOnly(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID := createHandlerTestAgent(t, "comment-edit-agent", nil)
	var issueID string
	if err := testPool.QueryRow(ctx, `INSERT INTO issue (workspace_id, title, creator_type, creator_id, number) VALUES ($1,'comment edit','member',$2, 990462) RETURNING id`,
		testWorkspaceID, testUserID).Scan(&issueID); err != nil {
		t.Fatalf("create issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })
	comment := func(authorType, authorID string) string {
		var id string
		if err := testPool.QueryRow(ctx, `INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content) VALUES ($1,$2,$3,$4,'before') RETURNING id`,
			issueID, testWorkspaceID, authorType, authorID).Scan(&id); err != nil {
			t.Fatalf("create comment: %v", err)
		}
		return id
	}
	own, others := comment("agent", agentID), comment("member", testUserID)
	var taskID string
	if err := testPool.QueryRow(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status) VALUES ($1,$2,$3,'cancelled') RETURNING id`,
		agentID, handlerTestRuntimeID(t), issueID).Scan(&taskID); err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, taskID) })

	for _, tc := range []struct {
		audit, commentID string
		want             int
	}{{"", own, 200}, {"", others, 403}, {"true", others, 200}} {
		t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", tc.audit)
		req := newRequest("PUT", "/api/comments/"+tc.commentID, map[string]any{"content": "after"})
		req.Header.Set("X-Actor-Source", "task_token")
		req.Header.Set("X-Agent-ID", agentID)
		req.Header.Set("X-Task-ID", taskID)
		req = req.WithContext(middleware.WithTaskTokenScope(req.Context(), middleware.TaskTokenScope{
			TaskID: taskID, AgentID: agentID, WorkspaceID: testWorkspaceID, CredentialUserID: testUserID,
		}))
		w := httptest.NewRecorder()
		testHandler.UpdateComment(w, withURLParam(req, "commentId", tc.commentID))
		if w.Code != tc.want {
			t.Errorf("audit=%q own=%v: got %d, want %d: %s", tc.audit, tc.commentID == own, w.Code, tc.want, w.Body.String())
		}
	}
}
