package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The requester stored on an issue task is for authorization. Reporting it to
// the daemon would present bot-started work as the owner speaking.
func TestClaimTaskByRuntime_IssueTaskDoesNotReportStoredRequester(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createClaimReclaimRuntime(t, ctx, "Stored requester runtime")
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Stored requester agent")
	var taskID string
	if err := testPool.QueryRow(ctx, `INSERT INTO agent_task_queue(agent_id,runtime_id,issue_id,status,priority,initiator_user_id)
		VALUES($1,$2,$3,'queued',0,$4) RETURNING id`, agentID, runtimeID, issueID, testUserID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testPool.Exec(ctx, `DELETE FROM agent_task_queue WHERE id=$1`, taskID) })

	w := httptest.NewRecorder()
	req := newDaemonTokenRequest("POST", "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil, testWorkspaceID, "stored-requester-claim")
	testHandler.ClaimTaskByRuntime(w, withURLParam(req, "runtimeId", runtimeID))
	if w.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Task map[string]any `json:"task"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Task["id"] != taskID {
		t.Fatalf("claimed %v, want %s (err=%v)", resp.Task["id"], taskID, err)
	}
	for _, field := range []string{"initiator_type", "initiator_id", "initiator_name", "initiator_email", "initiator_is_workspace_owner"} {
		if value, present := resp.Task[field]; present {
			t.Errorf("%s=%v reported for an issue task", field, value)
		}
	}
}
