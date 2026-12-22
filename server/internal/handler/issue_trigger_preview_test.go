package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// seededReadyAgentID returns a workspace agent that has a runtime bound (the
// fixture's first agent), so WillEnqueueRun treats it as ready.
func seededReadyAgentID(t *testing.T) string {
	t.Helper()
	var id string
	if err := testPool.QueryRow(context.Background(), `
		SELECT id FROM agent WHERE workspace_id = $1 AND runtime_id IS NOT NULL
		ORDER BY created_at ASC LIMIT 1
	`, testWorkspaceID).Scan(&id); err != nil {
		t.Fatalf("load ready agent: %v", err)
	}
	return id
}

func previewIssueTrigger(t *testing.T, body map[string]any) IssueTriggerPreviewResponse {
	t.Helper()
	w := httptest.NewRecorder()
	req := newRequest("POST", "/api/issues/preview-trigger?workspace_id="+testWorkspaceID, body)
	testHandler.PreviewIssueTrigger(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PreviewIssueTrigger: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp IssueTriggerPreviewResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	return resp
}

func createIssueForTest(t *testing.T, body map[string]any) IssueResponse {
	t.Helper()
	w := httptest.NewRecorder()
	req := newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, body)
	testHandler.CreateIssue(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("CreateIssue: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var created IssueResponse
	if err := json.NewDecoder(w.Body).Decode(&created); err != nil {
		t.Fatalf("decode issue: %v", err)
	}
	t.Cleanup(func() {
		r := withURLParam(newRequest("DELETE", "/api/issues/"+created.ID, nil), "id", created.ID)
		testHandler.DeleteIssue(httptest.NewRecorder(), r)
	})
	return created
}

func taskCountFor(t *testing.T, issueID, agentID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2
	`, issueID, agentID).Scan(&n); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	return n
}

func TestCreateIssuePoolDispatchClaimsUnassignedTodo(t *testing.T) {
	// The fixture's ready agent is explicitly made idle so the pool has a
	// deterministic eligible worker. The request itself has no assignee.
	workerID := seededReadyAgentID(t)
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET status = 'idle' WHERE id = $1`, workerID); err != nil {
		t.Fatalf("mark pool worker idle: %v", err)
	}
	issue := createIssueForTest(t, map[string]any{
		"title":         "pool auto-claim regression",
		"status":        "todo",
		"pool_dispatch": true,
	})
	var assigneeID string
	if err := testPool.QueryRow(context.Background(), `SELECT assignee_id FROM issue WHERE id = $1`, issue.ID).Scan(&assigneeID); err != nil {
		t.Fatalf("load pool assignment: %v", err)
	}
	if assigneeID == "" {
		t.Fatal("pool dispatch left todo unassigned")
	}
	if taskCountFor(t, issue.ID, assigneeID) != 1 {
		t.Fatalf("expected one queued task for pool claim, issue=%s agent=%s", issue.ID, assigneeID)
	}
}

func TestPoolDispatchDoesNotClaimExistingOrdinaryTodo(t *testing.T) {
	workerID := seededReadyAgentID(t)
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET status = 'idle' WHERE id = $1`, workerID); err != nil {
		t.Fatal(err)
	}
	ordinary := createIssueForTest(t, map[string]any{
		"title":  "ordinary todo must remain unassigned",
		"status": "todo",
	})
	optIn := createIssueForTest(t, map[string]any{
		"title":         "only this explicit pool todo may be claimed",
		"status":        "todo",
		"pool_dispatch": true,
	})
	var ordinaryAssignee pgtype.UUID
	if err := testPool.QueryRow(context.Background(), `SELECT assignee_id FROM issue WHERE id = $1`, ordinary.ID).Scan(&ordinaryAssignee); err != nil {
		t.Fatal(err)
	}
	if ordinaryAssignee.Valid {
		t.Fatalf("ordinary non-opt-in todo was claimed by %s", ordinaryAssignee.String())
	}
	var optInAssignee string
	if err := testPool.QueryRow(context.Background(), `SELECT assignee_id FROM issue WHERE id = $1`, optIn.ID).Scan(&optInAssignee); err != nil || optInAssignee == "" {
		t.Fatalf("opt-in todo was not claimed: %v", err)
	}
	if taskCountFor(t, optIn.ID, optInAssignee) != 1 {
		t.Fatal("opt-in todo did not enqueue exactly one task")
	}
}

// TestPreviewIssueTrigger_CreateAgentVsBacklog covers the create entry point:
// an active status with an agent assignee previews one run; the same assignee
// parked in backlog previews none.
func TestPreviewIssueTrigger_CreateAgentVsBacklog(t *testing.T) {
	agentID := seededReadyAgentID(t)

	active := previewIssueTrigger(t, map[string]any{
		"is_create":     true,
		"assignee_type": "agent",
		"assignee_id":   agentID,
		"status":        "todo",
	})
	if active.TotalCount != 1 || len(active.Triggers) != 1 {
		t.Fatalf("active create: expected 1 trigger, got %+v", active)
	}
	if active.Triggers[0].AgentID != agentID || active.Triggers[0].Source != "assign" {
		t.Fatalf("active create: wrong trigger %+v", active.Triggers[0])
	}

	backlog := previewIssueTrigger(t, map[string]any{
		"is_create":     true,
		"assignee_type": "agent",
		"assignee_id":   agentID,
		"status":        "backlog",
	})
	if backlog.TotalCount != 0 {
		t.Fatalf("backlog create: expected 0 triggers, got %+v", backlog)
	}
}

// TestPreviewIssueTrigger_MemberNoTrigger verifies a member assignee never
// previews a run.
func TestPreviewIssueTrigger_MemberNoTrigger(t *testing.T) {
	resp := previewIssueTrigger(t, map[string]any{
		"is_create":     true,
		"assignee_type": "member",
		"assignee_id":   testUserID,
		"status":        "todo",
	})
	if resp.TotalCount != 0 {
		t.Fatalf("member assignee: expected 0 triggers, got %+v", resp)
	}
}

// TestPreviewIssueTrigger_BatchAggregates verifies the batch shape: two
// agent-assigned issues moving out of backlog preview two distinct runs.
func TestPreviewIssueTrigger_BatchAggregates(t *testing.T) {
	agentID := seededReadyAgentID(t)
	i1 := createIssueForTest(t, map[string]any{"title": "batch preview 1", "status": "backlog", "assignee_type": "agent", "assignee_id": agentID})
	i2 := createIssueForTest(t, map[string]any{"title": "batch preview 2", "status": "backlog", "assignee_type": "agent", "assignee_id": agentID})

	resp := previewIssueTrigger(t, map[string]any{
		"issue_ids": []string{i1.ID, i2.ID},
		"status":    "todo",
	})
	if resp.TotalCount != 2 {
		t.Fatalf("batch promote: expected total_count 2, got %+v", resp)
	}
	seen := map[string]bool{}
	for _, tr := range resp.Triggers {
		if tr.Source != "status" {
			t.Fatalf("batch promote: expected source=status, got %q", tr.Source)
		}
		seen[tr.IssueID] = true
	}
	if !seen[i1.ID] || !seen[i2.ID] {
		t.Fatalf("batch promote: missing an issue in %+v", resp.Triggers)
	}
}

// TestPreviewIssueTrigger_MatchesWritePath is the core invariant: when preview
// says a run will start, the real write path enqueues it; when preview says it
// won't, the write path enqueues nothing.
func TestPreviewIssueTrigger_MatchesWritePath(t *testing.T) {
	agentID := seededReadyAgentID(t)

	// Case 1: preview says assign will start → write path enqueues.
	issue := createIssueForTest(t, map[string]any{"title": "match write 1", "status": "todo"})
	pv := previewIssueTrigger(t, map[string]any{
		"issue_ids":     []string{issue.ID},
		"assignee_type": "agent",
		"assignee_id":   agentID,
	})
	if pv.TotalCount != 1 {
		t.Fatalf("preview assign: expected 1, got %+v", pv)
	}
	w := httptest.NewRecorder()
	req := withURLParam(newRequest("PUT", "/api/issues/"+issue.ID, map[string]any{"assignee_type": "agent", "assignee_id": agentID}), "id", issue.ID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue assign: %d %s", w.Code, w.Body.String())
	}
	if got := taskCountFor(t, issue.ID, agentID); got == 0 {
		t.Fatalf("preview promised a run but write path enqueued none")
	}

	// Case 2: preview says backlog assign will NOT start → write enqueues none.
	issue2 := createIssueForTest(t, map[string]any{"title": "match write 2", "status": "backlog"})
	pv2 := previewIssueTrigger(t, map[string]any{
		"issue_ids":     []string{issue2.ID},
		"assignee_type": "agent",
		"assignee_id":   agentID,
		"status":        "backlog",
	})
	if pv2.TotalCount != 0 {
		t.Fatalf("preview backlog assign: expected 0, got %+v", pv2)
	}
	w2 := httptest.NewRecorder()
	req2 := withURLParam(newRequest("PUT", "/api/issues/"+issue2.ID, map[string]any{"assignee_type": "agent", "assignee_id": agentID}), "id", issue2.ID)
	testHandler.UpdateIssue(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("UpdateIssue backlog assign: %d %s", w2.Code, w2.Body.String())
	}
	if got := taskCountFor(t, issue2.ID, agentID); got != 0 {
		t.Fatalf("preview said no run for backlog assign but write path enqueued %d", got)
	}
}

// TestUpdateIssueSuppressRunSkipsEnqueue verifies suppress_run applies the
// assignee change but starts no run, while the same write without it does.
func TestUpdateIssueSuppressRunSkipsEnqueue(t *testing.T) {
	agentID := seededReadyAgentID(t)

	// Suppressed assign: assignee set, no task.
	suppressed := createIssueForTest(t, map[string]any{"title": "suppress on", "status": "todo"})
	w := httptest.NewRecorder()
	req := withURLParam(newRequest("PUT", "/api/issues/"+suppressed.ID, map[string]any{
		"assignee_type": "agent", "assignee_id": agentID, "suppress_run": true,
	}), "id", suppressed.ID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue suppressed: %d %s", w.Code, w.Body.String())
	}
	if got := taskCountFor(t, suppressed.ID, agentID); got != 0 {
		t.Fatalf("suppress_run=true should not enqueue, got %d tasks", got)
	}

	// Control: same write without suppress_run enqueues.
	control := createIssueForTest(t, map[string]any{"title": "suppress off", "status": "todo"})
	w2 := httptest.NewRecorder()
	req2 := withURLParam(newRequest("PUT", "/api/issues/"+control.ID, map[string]any{
		"assignee_type": "agent", "assignee_id": agentID,
	}), "id", control.ID)
	testHandler.UpdateIssue(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("UpdateIssue control: %d %s", w2.Code, w2.Body.String())
	}
	if got := taskCountFor(t, control.ID, agentID); got == 0 {
		t.Fatalf("control (no suppress_run) should enqueue, got 0 tasks")
	}
}

// TestUpdateIssueHandoffNotePersistsOnTask verifies an assign carrying a
// handoff_note writes that note onto the enqueued task (the daemon then renders
// it), while a suppressed assign with a note enqueues nothing at all.
func TestUpdateIssueHandoffNotePersistsOnTask(t *testing.T) {
	agentID := seededReadyAgentID(t)
	note := "Only touch the login flow."

	issue := createIssueForTest(t, map[string]any{"title": "handoff persist", "status": "todo"})
	w := httptest.NewRecorder()
	req := withURLParam(newRequest("PUT", "/api/issues/"+issue.ID, map[string]any{
		"assignee_type": "agent", "assignee_id": agentID, "handoff_note": note,
	}), "id", issue.ID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue with handoff: %d %s", w.Code, w.Body.String())
	}

	var stored string
	if err := testPool.QueryRow(context.Background(), `
		SELECT COALESCE(handoff_note, '') FROM agent_task_queue
		WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1
	`, issue.ID, agentID).Scan(&stored); err != nil {
		t.Fatalf("read task handoff_note: %v", err)
	}
	if stored != note {
		t.Fatalf("expected task handoff_note %q, got %q", note, stored)
	}

	// Suppressed assign with a note: no task at all (no run to inject into).
	suppressed := createIssueForTest(t, map[string]any{"title": "handoff suppressed", "status": "todo"})
	w2 := httptest.NewRecorder()
	req2 := withURLParam(newRequest("PUT", "/api/issues/"+suppressed.ID, map[string]any{
		"assignee_type": "agent", "assignee_id": agentID, "handoff_note": note, "suppress_run": true,
	}), "id", suppressed.ID)
	testHandler.UpdateIssue(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("UpdateIssue suppressed handoff: %d %s", w2.Code, w2.Body.String())
	}
	if got := taskCountFor(t, suppressed.ID, agentID); got != 0 {
		t.Fatalf("suppressed handoff should enqueue no task, got %d", got)
	}
}

// TestPreviewIssueTrigger_MalformedBody verifies the endpoint rejects a
// malformed body with 400 rather than a 500 or a silent empty result.
func TestPreviewIssueTrigger_MalformedBody(t *testing.T) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/issues/preview-trigger?workspace_id="+testWorkspaceID, strings.NewReader("{not json"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", testUserID)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)
	testHandler.PreviewIssueTrigger(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed body: expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestBlockedIssueDoesNotEnqueueOnReassignment(t *testing.T) {
	agentID := seededReadyAgentID(t)
	for _, status := range []string{"blocked", "done", "cancelled", "todo"} {
		t.Run(status, func(t *testing.T) {
			issue := createIssueForTest(t, map[string]any{"title": "parked assignment " + status, "status": status})
			body := map[string]any{"assignee_type": "agent", "assignee_id": agentID}
			preview := previewIssueTrigger(t, map[string]any{"issue_ids": []string{issue.ID}, "assignee_type": "agent", "assignee_id": agentID})
			resp := httptest.NewRecorder()
			req := newRequest("PATCH", "/api/issues/"+issue.ID, body)
			testHandler.UpdateIssue(resp, withURLParam(req, "id", issue.ID))
			if resp.Code != http.StatusOK {
				t.Fatalf("assign issue: %d %s", resp.Code, resp.Body)
			}
			want := 0
			if status == "todo" {
				want = 1
			}
			if count := taskCountFor(t, issue.ID, agentID); count != want || preview.TotalCount != want {
				t.Fatalf("status=%s enqueue=%d preview=%d want=%d", status, count, preview.TotalCount, want)
			}
		})
	}
}

func TestStartTaskRechecksBlockedIssue(t *testing.T) {
	ctx := context.Background()
	agentID := seededReadyAgentID(t)
	issue := createIssueForTest(t, map[string]any{"title": "assignment queued before block", "status": "todo", "assignee_type": "agent", "assignee_id": agentID})
	var taskID pgtype.UUID
	if err := testPool.QueryRow(ctx, `
   UPDATE agent_task_queue SET status = 'dispatched', dispatched_at = now()
   WHERE issue_id = $1 AND status = 'queued' RETURNING id
 `, issue.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, "UPDATE issue SET status = 'blocked' WHERE id = $1", issue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.TaskService.StartTask(ctx, taskID); err == nil {
		t.Fatal("start allowed after issue became blocked")
	}
	task, err := testHandler.Queries.GetAgentTask(ctx, taskID)
	if err != nil || task.Status != "cancelled" || task.StartedAt.Valid {
		t.Fatalf("task status=%s started=%v err=%v", task.Status, task.StartedAt.Valid, err)
	}
}

func TestResumeBlockedIssueEnqueue(t *testing.T) {
	agentID := seededReadyAgentID(t)
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) {
			update := func(issueID string, body map[string]any, taskID string) {
				t.Helper()
				w := httptest.NewRecorder()
				req := withURLParam(newRequest("PATCH", "/api/issues/"+issueID, body), "id", issueID)
				handler := testHandler.UpdateIssue
				if mode == "batch" {
					req = newRequest("POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID, map[string]any{
						"issue_ids": []string{issueID}, "updates": body,
					})
					handler = testHandler.BatchUpdateIssues
				}
				if taskID != "" {
					req.Header.Set("X-Agent-ID", agentID)
					req.Header.Set("X-Task-ID", taskID)
				}
				handler(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("update: %d %s", w.Code, w.Body)
				}
				if mode == "batch" {
					var result struct {
						Updated int `json:"updated"`
					}
					if err := json.NewDecoder(w.Body).Decode(&result); err != nil || result.Updated != 1 {
						t.Fatalf("batch updated %d issues, decode error: %v", result.Updated, err)
					}
				}
			}

			t.Run("member resumes once", func(t *testing.T) {
				issue := createIssueForTest(t, map[string]any{"title": "resume after parked assignment", "status": "blocked"})
				update(issue.ID, map[string]any{"assignee_type": "agent", "assignee_id": agentID}, "")
				if got := taskCountFor(t, issue.ID, agentID); got != 0 {
					t.Fatalf("blocked assignment queued %d tasks, want 0", got)
				}

				preview := previewIssueTrigger(t, map[string]any{"issue_ids": []string{issue.ID}, "status": "todo"})
				update(issue.ID, map[string]any{"status": "todo"}, "")
				if got := taskCountFor(t, issue.ID, agentID); got != 1 || preview.TotalCount != 1 {
					t.Fatalf("resume queued %d tasks and previewed %d, want 1 each", got, preview.TotalCount)
				}
				update(issue.ID, map[string]any{"status": "todo"}, "")
				if got := taskCountFor(t, issue.ID, agentID); got != 1 {
					t.Fatalf("repeated todo left %d tasks, want 1", got)
				}
			})

			t.Run("agent does not trigger itself", func(t *testing.T) {
				issue := createIssueForTest(t, map[string]any{
					"title": "resume from current task", "status": "todo",
					"assignee_type": "agent", "assignee_id": agentID,
				})
				ctx := context.Background()
				var taskID string
				if err := testPool.QueryRow(ctx, `
					UPDATE agent_task_queue SET status = 'running', started_at = now()
					WHERE issue_id = $1 AND agent_id = $2 RETURNING id
				`, issue.ID, agentID).Scan(&taskID); err != nil {
					t.Fatal(err)
				}
				if _, err := testPool.Exec(ctx, "UPDATE issue SET status = 'blocked' WHERE id = $1", issue.ID); err != nil {
					t.Fatal(err)
				}

				update(issue.ID, map[string]any{"status": "todo"}, taskID)
				if got := taskCountFor(t, issue.ID, agentID); got != 1 {
					t.Fatalf("agent resume left %d tasks, want only the running task", got)
				}
			})
		})
	}
}
