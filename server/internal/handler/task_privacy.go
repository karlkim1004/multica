package handler

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// readableTasks returns the subset of tasks whose content (transcript, result,
// error text) the caller may read. The rule itself lives in the
// ListTaskAudiences query, which the realtime fanout uses too. A task running
// under its own task token may always read itself.
func (h *Handler) readableTasks(r *http.Request, taskIDs []pgtype.UUID) (map[pgtype.UUID]bool, error) {
	readable := make(map[pgtype.UUID]bool, len(taskIDs))
	if len(taskIDs) == 0 {
		return readable, nil
	}
	rows, err := h.Queries.ListTaskAudiences(r.Context(), taskIDs)
	if err != nil {
		return nil, err
	}
	userID := requestUserID(r)
	ownTask := ""
	if r.Header.Get("X-Actor-Source") == "task_token" {
		ownTask = r.Header.Get("X-Task-ID")
	}
	for _, row := range rows {
		readable[row.TaskID] = !row.Restricted ||
			(row.ReaderID.Valid && uuidToString(row.ReaderID) == userID) ||
			(ownTask != "" && uuidToString(row.TaskID) == ownTask)
	}
	return readable, nil
}

// tasksToResponse maps tasks for a member-facing list. Tasks whose content the
// caller may not read stay in the list, because agent presence and run history
// are derived from their status and timestamps, but lose every free-text field.
func (h *Handler) tasksToResponse(r *http.Request, tasks []db.AgentTaskQueue, workspaceID string) ([]AgentTaskResponse, error) {
	ids := make([]pgtype.UUID, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	readable, err := h.readableTasks(r, ids)
	if err != nil {
		return nil, err
	}
	resp := make([]AgentTaskResponse, len(tasks))
	for i, t := range tasks {
		resp[i] = taskToResponse(t, workspaceID)
		if !readable[t.ID] {
			resp[i] = withoutTaskContent(resp[i])
		}
	}
	return resp, nil
}

// taskToCallerResponse is tasksToResponse for the single task returned by a
// write (cancel, rerun, daemon status reports). The write has already happened,
// so a failed lookup hides the content instead of failing the request.
func (h *Handler) taskToCallerResponse(r *http.Request, task db.AgentTaskQueue, workspaceID string) AgentTaskResponse {
	resp, err := h.tasksToResponse(r, []db.AgentTaskQueue{task}, workspaceID)
	if err != nil {
		slog.Warn("task content withheld: reader lookup failed", "task_id", uuidToString(task.ID), "error", err)
		return withoutTaskContent(taskToResponse(task, workspaceID))
	}
	return resp[0]
}

func withoutTaskContent(resp AgentTaskResponse) AgentTaskResponse {
	resp.Result = nil
	resp.Error = nil
	resp.TriggerSummary = nil
	resp.HandoffNote = ""
	return resp
}

// requireTaskReader rejects callers who may not read the task's content.
func (h *Handler) requireTaskReader(w http.ResponseWriter, r *http.Request, task db.AgentTaskQueue) bool {
	readable, err := h.readableTasks(r, []pgtype.UUID{task.ID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve task access")
		return false
	}
	if !readable[task.ID] {
		writeError(w, http.StatusForbidden, "not your task")
		return false
	}
	return true
}

// taskTokenCanReadTranscript narrows readableTasks for a task token reading
// another task's messages: a private agent's history needs access to that
// agent, and restricted content (chats and reports sent to a chat) needs the
// requester to be its reader, or else the chat this task was started from.
func (h *Handler) taskTokenCanReadTranscript(r *http.Request, task db.AgentTaskQueue, workspaceID string) (bool, error) {
	ctx := r.Context()
	scope, ok := middleware.TaskTokenScopeFromContext(ctx)
	if !ok || uuidToString(task.ID) == scope.TaskID {
		return true, nil
	}
	agent, err := h.Queries.GetAgent(ctx, task.AgentID)
	if err != nil {
		return false, err
	}
	if !h.canAccessPrivateAgent(ctx, agent, "agent", scope.AgentID, workspaceID) {
		return false, nil
	}
	rows, err := h.Queries.ListTaskAudiences(ctx, []pgtype.UUID{task.ID})
	if err != nil {
		return false, err
	}
	strict := len(rows) == 1
	if strict && rows[0].Restricted {
		if scope.InitiatorUserID != "" {
			strict = rows[0].ReaderID.Valid && uuidToString(rows[0].ReaderID) == scope.InitiatorUserID
		} else {
			strict = task.ChatSessionID.Valid && uuidToString(task.ChatSessionID) == scope.ChatSessionID
		}
	}
	return taskTokenDecision(ctx, strict, true, "task.transcript"), nil
}
