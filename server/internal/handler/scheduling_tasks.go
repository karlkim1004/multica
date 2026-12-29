package handler

import (
	"encoding/json"
	"net/http"

	db "github.com/multica-ai/multica/server/pkg/db/generated"

	"github.com/jackc/pgx/v5/pgtype"
)

// Keep the active set aligned with ListWorkspaceAgentTaskSnapshot. Issue
// history includes every status, including cancelled tasks and receipt tasks
// which may no longer be the newest task on an issue.
const schedulingTasksSQL = `
WITH latest_success AS (
    SELECT DISTINCT ON (agent_id) id, agent_id, completed_at
    FROM agent_task_queue
    WHERE $3 AND agent_id = ANY($1::uuid[]) AND status = 'completed'
      AND completed_at IS NOT NULL
    ORDER BY agent_id, completed_at DESC, created_at DESC, id DESC
), relevant AS (
    SELECT id FROM agent_task_queue
    WHERE agent_id = ANY($1::uuid[])
      AND status IN ('queued', 'dispatched', 'running', 'waiting_local_directory')
    UNION
    SELECT id FROM agent_task_queue
    WHERE agent_id = ANY($1::uuid[]) AND issue_id = ANY($2::uuid[])
    UNION
    SELECT id FROM agent_task_queue
    WHERE agent_id = $4::uuid AND agent_id = ANY($1::uuid[])
      AND COALESCE(started_at, created_at) >= now() - interval '1 hour'
    UNION
    SELECT id FROM agent_task_queue
    WHERE agent_id = ANY($1::uuid[]) AND agent_id = ANY($5::uuid[])
      AND created_at >= now() - interval '1 hour'
    UNION
    SELECT id FROM agent_task_queue
    WHERE agent_id = ANY($1::uuid[]) AND id = ANY($6::uuid[])
    UNION
    SELECT id FROM latest_success
    UNION
    SELECT q.id FROM agent_task_queue q
    LEFT JOIN latest_success s ON s.agent_id = q.agent_id
    WHERE $3 AND q.agent_id = ANY($1::uuid[]) AND q.status = 'failed'
      AND q.completed_at IS NOT NULL
      AND (s.completed_at IS NULL OR q.completed_at > s.completed_at)
)
SELECT q.id, q.agent_id, q.runtime_id, q.issue_id, q.status, q.created_at,
       q.started_at, q.completed_at, q.error, q.failure_reason,
       q.chat_session_id, q.autopilot_run_id, q.trigger_comment_id,
       CASE WHEN q.status = 'running' THEN q.work_dir END,
       CASE WHEN q.id = ANY($6::uuid[]) THEN COALESCE(q.result, 'null'::jsonb) END,
       CASE WHEN q.id = ANY($6::uuid[]) THEN q.attempt END
FROM relevant r JOIN agent_task_queue q ON q.id = r.id
ORDER BY q.created_at DESC, q.id DESC
`

type schedulingTask struct {
	Kind          string          `json:"kind"`
	ChatSessionID string          `json:"chat_session_id,omitempty"`
	WorkDir       string          `json:"work_dir,omitempty"`
	ID            string          `json:"id"`
	AgentID       string          `json:"agent_id"`
	RuntimeID     string          `json:"runtime_id"`
	IssueID       string          `json:"issue_id"`
	Status        string          `json:"status"`
	CreatedAt     string          `json:"created_at"`
	StartedAt     *string         `json:"started_at"`
	CompletedAt   *string         `json:"completed_at"`
	Error         *string         `json:"error,omitempty"`
	FailureReason *string         `json:"failure_reason,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	Attempt       *int32          `json:"attempt,omitempty"`
}

func (h *Handler) ListSchedulingTasks(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	member, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}
	var request struct {
		IssueIDs              []string `json:"issue_ids"`
		IncludeAuth           bool     `json:"include_auth"`
		RecentCreatedAgentIDs []string `json:"recent_created_agent_ids"`
		TaskIDs               []string `json:"task_ids"`
		RecentAgentID         string   `json:"recent_agent_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid scheduling task request")
		return
	}
	issueIDs := make([]pgtype.UUID, 0, len(request.IssueIDs))
	for _, id := range request.IssueIDs {
		value, ok := parseUUIDOrBadRequest(w, id, "issue_id")
		if !ok {
			return
		}
		issueIDs = append(issueIDs, value)
	}

	var recentAgentID pgtype.UUID
	if request.RecentAgentID != "" {
		value, ok := parseUUIDOrBadRequest(w, request.RecentAgentID, "recent_agent_id")
		if !ok {
			return
		}
		recentAgentID = value
	}

	recentCreatedAgentIDs := make([]pgtype.UUID, 0, len(request.RecentCreatedAgentIDs))
	for _, id := range request.RecentCreatedAgentIDs {
		value, ok := parseUUIDOrBadRequest(w, id, "recent_created_agent_id")
		if !ok {
			return
		}
		recentCreatedAgentIDs = append(recentCreatedAgentIDs, value)
	}
	taskIDs := make([]pgtype.UUID, 0, len(request.TaskIDs))
	for _, id := range request.TaskIDs {
		value, ok := parseUUIDOrBadRequest(w, id, "task_id")
		if !ok {
			return
		}
		taskIDs = append(taskIDs, value)
	}

	actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
	allowed, ok := h.accessibleAgentIDs(r.Context(), workspaceID, actorType, actorID, member.Role)
	if !ok {
		writeError(w, http.StatusInternalServerError, "failed to resolve agent access")
		return
	}
	agentIDs := make([]pgtype.UUID, 0, len(allowed))
	visibleIDs := make([]string, 0, len(allowed))
	for id := range allowed {
		agentIDs = append(agentIDs, parseUUID(id))
		visibleIDs = append(visibleIDs, id)
	}

	rows, err := h.DB.Query(r.Context(), schedulingTasksSQL, agentIDs, issueIDs, request.IncludeAuth, recentAgentID, recentCreatedAgentIDs, taskIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list scheduling tasks")
		return
	}
	defer rows.Close()
	tasks := make([]schedulingTask, 0)
	rowIDs := make([]pgtype.UUID, 0)
	for rows.Next() {
		var result json.RawMessage
		var attempt *int32
		var id, agentID, runtimeID, issueID pgtype.UUID
		var created, started, completed pgtype.Timestamptz
		var taskError, failureReason, workDir pgtype.Text
		var chatSessionID, autopilotRunID, triggerCommentID pgtype.UUID
		var status string
		if err := rows.Scan(&id, &agentID, &runtimeID, &issueID, &status, &created,
			&started, &completed, &taskError, &failureReason, &chatSessionID, &autopilotRunID, &triggerCommentID, &workDir,
			&result, &attempt); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read scheduling tasks")
			return
		}
		rowIDs = append(rowIDs, id)
		tasks = append(tasks, schedulingTask{
			ID: uuidToString(id), AgentID: uuidToString(agentID),
			RuntimeID: uuidToString(runtimeID), IssueID: uuidToString(issueID),
			Kind: computeTaskKind(db.AgentTaskQueue{
				IssueID: issueID, ChatSessionID: chatSessionID, AutopilotRunID: autopilotRunID, TriggerCommentID: triggerCommentID,
			}),
			ChatSessionID: uuidToString(chatSessionID), WorkDir: workDir.String,
			Status: status, CreatedAt: timestampToString(created),
			StartedAt: timestampToPtr(started), CompletedAt: timestampToPtr(completed),
			Error: textToPtr(taskError), FailureReason: textToPtr(failureReason),
			Result: result, Attempt: attempt,
		})
	}
	if rows.Err() != nil {
		writeError(w, http.StatusInternalServerError, "failed to read scheduling tasks")
		return
	}
	rows.Close()
	readable, err := h.readableTasks(r, rowIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve task access")
		return
	}
	for i, id := range rowIDs {
		if !readable[id] {
			tasks[i].Error = nil
			if tasks[i].Result != nil {
				// Keep "requested but empty" distinct from "not requested".
				tasks[i].Result = json.RawMessage("null")
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		AgentIDs []string         `json:"agent_ids"`
		Tasks    []schedulingTask `json:"tasks"`
	}{AgentIDs: visibleIDs, Tasks: tasks})
}
