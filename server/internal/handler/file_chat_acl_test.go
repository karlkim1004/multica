package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func TestChatAttachmentAccess(t *testing.T) {
	if testPool == nil {
		t.Skip("test database not available")
	}
	ctx := context.Background()
	store := &mockStorage{}
	origStorage, origCfg, origSigner := testHandler.Storage, testHandler.cfg, testHandler.CFSigner
	testHandler.Storage, testHandler.CFSigner = store, nil
	testHandler.cfg.AttachmentDownloadMode = "proxy"
	t.Cleanup(func() {
		testHandler.Storage, testHandler.cfg, testHandler.CFSigner = origStorage, origCfg, origSigner
	})

	// Same route wrappers as production.
	router := chi.NewRouter()
	router.Get("/uploads/*", testHandler.ServeLocalUpload)
	router.Get("/api/attachments/{id}/download", testHandler.DownloadAttachment)
	router.Group(func(r chi.Router) {
		r.Use(middleware.RequireWorkspaceMember(testHandler.Queries))
		r.Get("/api/attachments/{id}", testHandler.GetAttachmentByID)
		r.Get("/api/attachments/{id}/content", testHandler.GetAttachmentContent)
		r.Delete("/api/attachments/{id}", testHandler.DeleteAttachment)
	})

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	scan := func(query string, args ...any) string {
		t.Helper()
		var id string
		if err := testPool.QueryRow(ctx, query, args...).Scan(&id); err != nil {
			t.Fatalf("query %q: %v", query, err)
		}
		return id
	}

	agentID := createHandlerTestAgent(t, "chat-attachment-acl", nil)
	sessionID := createHandlerTestChatSession(t, agentID)
	messageID := scan(`INSERT INTO chat_message (chat_session_id, role, content) VALUES ($1, 'user', 'hi') RETURNING id`, sessionID)
	chatTaskID := createHandlerTestTaskForAgent(t, agentID)
	exec(`UPDATE agent_task_queue SET chat_session_id = $1 WHERE id = $2`, sessionID, chatTaskID)
	otherTaskID := createHandlerTestTaskForAgent(t, agentID)
	issueID := scan(`INSERT INTO issue (workspace_id, title, creator_type, creator_id, number)
		VALUES ($1, 'chat attachment acl', 'member', $2, 990001) RETURNING id`, testWorkspaceID, testUserID)
	commentID := scan(`INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content)
		VALUES ($1, $2, 'member', $3, 'c') RETURNING id`, issueID, testWorkspaceID, testUserID)
	t.Cleanup(func() { exec(`DELETE FROM issue WHERE id = $1`, issueID) })

	member := createHandlerTestMember(t, "member")
	admin := scan(`INSERT INTO "user" (name, email) VALUES ('Chat ACL Admin', 'chat-acl-admin@multica.test') RETURNING id`)
	t.Cleanup(func() { exec(`DELETE FROM "user" WHERE id = $1`, admin) })
	exec(`INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'admin')`, testWorkspaceID, admin)
	outsider := scan(`INSERT INTO "user" (name, email) VALUES ('Chat ACL Outsider', 'chat-acl-outsider@multica.test') RETURNING id`)
	t.Cleanup(func() { exec(`DELETE FROM "user" WHERE id = $1`, outsider) })

	seed := func(name, set string, args ...any) string {
		t.Helper()
		key := "workspaces/chat-acl/" + name + ".txt"
		store.put(key, []byte("secret"))
		store.put("/uploads/"+key, []byte("secret"))
		id := seedAttachmentURL(t, "/uploads/"+key, name+".txt", "text/plain", 6)
		exec(`UPDATE attachment SET `+set+` WHERE id = $1`, append([]any{id}, args...)...)
		return id
	}

	do := func(method, path, userID, taskID string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-User-ID", userID)
		if method == "DELETE" || path[:5] == "/api/" {
			req.Header.Set("X-Workspace-ID", testWorkspaceID)
		}
		if taskID != "" {
			// The auth middleware stamps these for task tokens on every route.
			req.Header.Set("X-Workspace-ID", testWorkspaceID)
			req.Header.Set("X-Actor-Source", "task_token")
			req.Header.Set("X-Agent-ID", agentID)
			req.Header.Set("X-Task-ID", taskID)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code
	}
	paths := func(name, id string) map[string]string {
		return map[string]string{
			"download": "/api/attachments/" + id + "/download",
			"metadata": "/api/attachments/" + id,
			"content":  "/api/attachments/" + id + "/content",
			"uploads":  "/uploads/workspaces/chat-acl/" + name + ".txt",
		}
	}

	chatBindings := map[string]struct {
		set  string
		args []any
	}{
		"session-only": {`chat_session_id = $2`, []any{sessionID}},
		"message-only": {`chat_message_id = $2`, []any{messageID}},
		"both":         {`chat_session_id = $2, chat_message_id = $3`, []any{sessionID, messageID}},
	}
	for name, binding := range chatBindings {
		t.Run(name, func(t *testing.T) {
			id := seed(name, binding.set, binding.args...)
			cases := []struct {
				actor, userID, taskID string
				want                  int
			}{
				{"owner", testUserID, "", http.StatusOK},
				{"member", member, "", http.StatusForbidden},
				{"admin", admin, "", http.StatusForbidden},
				{"outsider", outsider, "", http.StatusNotFound},
				// Runtime owner differs from the chat owner.
				{"chat agent", member, chatTaskID, http.StatusOK},
				{"other task", member, otherTaskID, http.StatusForbidden},
			}
			for route, path := range paths(name, id) {
				for _, tc := range cases {
					if got := do("GET", path, tc.userID, tc.taskID); got != tc.want {
						t.Errorf("%s as %s: status = %d, want %d", route, tc.actor, got, tc.want)
					}
				}
			}
			del := "/api/attachments/" + id
			for userID, want := range map[string]int{member: 403, admin: 403, outsider: 404} {
				if got := do("DELETE", del, userID, ""); got != want {
					t.Errorf("delete: status = %d, want %d", got, want)
				}
			}
			if got := do("DELETE", del, admin, otherTaskID); got != http.StatusForbidden {
				t.Errorf("delete as other task: status = %d, want 403", got)
			}
			if got := do("DELETE", del, testUserID, ""); got != http.StatusNoContent {
				t.Errorf("delete as owner: status = %d, want 204", got)
			}
		})
	}

	// The chat agent keeps the existing uploader-or-admin delete rule.
	t.Run("chat agent delete", func(t *testing.T) {
		id := seed("agent-delete", `chat_session_id = $2`, sessionID)
		if got := do("DELETE", "/api/attachments/"+id, admin, chatTaskID); got != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", got)
		}
	})

	t.Run("issue and comment unchanged", func(t *testing.T) {
		for name, binding := range map[string]struct {
			set  string
			args []any
		}{
			"issue":   {`issue_id = $2, chat_session_id = $3`, []any{issueID, sessionID}},
			"comment": {`comment_id = $2`, []any{commentID}},
		} {
			id := seed(name, binding.set, binding.args...)
			for route, path := range paths(name, id) {
				if got := do("GET", path, member, ""); got != http.StatusOK {
					t.Errorf("%s %s: status = %d, want 200", name, route, got)
				}
			}
		}
	})

	t.Run("cannot be re-linked to an issue", func(t *testing.T) {
		for name, binding := range chatBindings {
			id := seed("relink-"+name, binding.set, binding.args...)
			testHandler.linkAttachmentsByIssueIDs(ctx, parseUUID(issueID), parseUUID(testWorkspaceID), []pgtype.UUID{parseUUID(id)})
			if got := do("GET", "/api/attachments/"+id+"/download", member, ""); got != http.StatusForbidden {
				t.Errorf("%s: status = %d, want 403", name, got)
			}
		}
	})
}
