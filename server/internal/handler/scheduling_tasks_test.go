package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestListSchedulingTasksScopesHistoryAndKeepsAuthEvidence(t *testing.T) {
	ctx := context.Background()
	agentID := createHandlerTestAgent(t, "scheduling-task-agent", []byte("{}"))
	var issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, number, creator_type, creator_id)
		VALUES ($1, 'scheduling task history', 403700, 'member', $2) RETURNING id
	`, testWorkspaceID, testUserID).Scan(&issueID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, "DELETE FROM issue WHERE id = $1", issueID) })

	now := time.Now().UTC().Truncate(time.Second)
	insert := func(status string, issue any, completed *time.Time, reason any) string {
		t.Helper()
		var id string
		if err := testPool.QueryRow(ctx, `
			INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, completed_at, failure_reason, result)
			VALUES ($1, $2, $3, $4, $5, $6, '{"discarded":"large task result"}')
			RETURNING id
		`, agentID, testRuntimeID, issue, status, completed, reason).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = testPool.Exec(ctx, "DELETE FROM agent_task_queue WHERE id = $1", id) })
		return id
	}
	before := now.Add(-time.Minute)
	after := now.Add(time.Minute)
	active := insert("waiting_local_directory", nil, nil, nil)
	receipt := insert("cancelled", issueID, &before, nil)
	success := insert("completed", nil, &now, nil)
	failure := insert("failed", nil, &after, "authentication_failed")
	oldFailure := insert("failed", nil, &before, "authentication_failed")
	if _, err := testPool.Exec(ctx, "UPDATE agent_task_queue SET created_at = $2 WHERE id = $1", failure, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	read := func(includeAuth bool, recentAgentID string) map[string]schedulingTask {
		t.Helper()
		body := map[string]any{"issue_ids": []string{issueID}, "include_auth": includeAuth, "recent_agent_id": recentAgentID}
		w := httptest.NewRecorder()
		testHandler.ListSchedulingTasks(w, newRequest(http.MethodPost, "/api/scheduling-tasks", body))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		if bytes.Contains(w.Body.Bytes(), []byte("large task result")) {
			t.Fatal("snapshot included task result")
		}
		var response struct {
			AgentIDs []string         `json:"agent_ids"`
			Tasks    []schedulingTask `json:"tasks"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		found := map[string]schedulingTask{}
		for _, task := range response.Tasks {
			if task.AgentID == agentID {
				found[task.ID] = task
			}
		}
		return found
	}
	tasks := read(true, "")
	for _, id := range []string{active, receipt, success, failure} {
		if _, ok := tasks[id]; !ok {
			t.Errorf("missing scheduling task %s", id)
		}
	}
	if _, ok := tasks[oldFailure]; ok {
		t.Error("included unrelated failure superseded by success")
	}
	if reason := tasks[failure].FailureReason; reason == nil || *reason != "authentication_failed" {
		t.Errorf("missing authentication evidence: %v", reason)
	}
	tasks = read(false, "")
	if len(tasks) != 2 || tasks[active].ID != active || tasks[receipt].ID != receipt {
		t.Errorf("active and issue-only snapshot returned %+v", tasks)
	}
	recent := []string{success, oldFailure, insert("cancelled", nil, &before, nil)}
	for range 2 {
		recent = append(recent, insert("completed", nil, &before, nil))
	}
	for _, id := range recent {
		if _, err := testPool.Exec(ctx, "UPDATE agent_task_queue SET started_at = $2 WHERE id = $1", id, before); err != nil {
			t.Fatal(err)
		}
	}
	expired := insert("cancelled", nil, &before, nil)
	if _, err := testPool.Exec(ctx, "UPDATE agent_task_queue SET started_at = $2 WHERE id = $1", expired, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	unstarted := insert("cancelled", nil, &before, nil)
	queued := insert("queued", nil, nil, nil)
	tasks = read(false, agentID)
	for _, id := range append(recent, unstarted, queued) {
		if _, ok := tasks[id]; !ok {
			t.Errorf("missing recent task %s", id)
		}
	}
	if len(tasks) != 4+len(recent) {
		t.Errorf("recent snapshot returned %d tasks, want %d", len(tasks), 4+len(recent))
	}
}

func TestListSchedulingTasksCreatedWindowAndChatRecovery(t *testing.T) {
	ctx := context.Background()
	first := createHandlerTestAgent(t, "snapshot-created-first", []byte("{}"))
	second := createHandlerTestAgent(t, "snapshot-created-second", []byte("{}"))
	var sessionID string
	if err := testPool.QueryRow(ctx, `
  INSERT INTO chat_session (workspace_id, agent_id, creator_id)
  VALUES ($1, $2, $3) RETURNING id
 `, testWorkspaceID, second, testUserID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, "DELETE FROM chat_session WHERE id = $1", sessionID) })
	insert := func(agent, age, status string, session any) string {
		t.Helper()
		var id string
		if err := testPool.QueryRow(ctx, `
   INSERT INTO agent_task_queue (agent_id, runtime_id, created_at, status, chat_session_id, work_dir)
   VALUES ($1, $2, now() - $3::interval, $4, $5, '/tmp/test-chat') RETURNING id
  `, agent, testRuntimeID, age, status, session).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = testPool.Exec(ctx, "DELETE FROM agent_task_queue WHERE id = $1", id) })
		return id
	}
	recentFirst := insert(first, "20 minutes", "completed", nil)
	recentSecond := insert(second, "20 minutes", "cancelled", nil)
	expired := insert(first, "2 hours", "completed", nil)
	running := insert(second, "2 hours", "running", sessionID)
	terminal := insert(second, "2 hours", "failed", sessionID)

	w := httptest.NewRecorder()
	testHandler.ListSchedulingTasks(w, newRequest(http.MethodPost, "/api/scheduling-tasks", map[string]any{
		"recent_created_agent_ids": []string{first, second},
		"task_ids":                 []string{terminal},
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var response struct {
		Tasks []schedulingTask `json:"tasks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	found := map[string]schedulingTask{}
	for _, task := range response.Tasks {
		found[task.ID] = task
	}
	for _, id := range []string{recentFirst, recentSecond, running, terminal} {
		if _, ok := found[id]; !ok {
			t.Errorf("missing task %s", id)
		}
	}
	if _, ok := found[expired]; ok {
		t.Error("included expired task")
	}
	if task := found[running]; task.Kind != "chat" || task.ChatSessionID != sessionID || task.WorkDir != "/tmp/test-chat" {
		t.Errorf("wrong running chat fields: %+v", task)
	}
	if task := found[terminal]; task.Status != "failed" || task.WorkDir != "" {
		t.Errorf("wrong terminal chat fields: %+v", task)
	}
}

func TestListSchedulingTasksOmitsPrivateAgentForPlainMember(t *testing.T) {
	agentID, ownerID, memberID := privateAgentTestFixture(t)
	taskID := createHandlerTestTaskForAgent(t, agentID)
	if _, err := testPool.Exec(context.Background(),
		"UPDATE agent_task_queue SET status = 'completed', started_at = now() WHERE id = $1", taskID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		userID  string
		visible bool
	}{
		{"owner", ownerID, true},
		{"plain member", memberID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			testHandler.ListSchedulingTasks(w, newRequestAs(tc.userID, http.MethodPost, "/api/scheduling-tasks", map[string]any{"recent_agent_id": agentID}))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			for _, id := range []string{agentID, taskID} {
				if bytes.Contains(w.Body.Bytes(), []byte(id)) != tc.visible {
					t.Errorf("unexpected visibility for %s in scheduling snapshot", id)
				}
			}
		})
	}
}
