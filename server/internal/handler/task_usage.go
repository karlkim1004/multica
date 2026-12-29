package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// TaskUsageResponse preserves provider/model detail and omits storage metadata.
type TaskUsageResponse struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
}

func taskUsageToResponse(row db.TaskUsage) TaskUsageResponse {
	return TaskUsageResponse{row.Provider, row.Model, row.InputTokens, row.OutputTokens, row.CacheReadTokens, row.CacheWriteTokens}
}

// requireChatTaskReader applies chat privacy to the execution record of a
// chat-backed task: only the member who opened the conversation, or the agent
// running that very task, may read it. Other tasks are unaffected.
func (h *Handler) requireChatTaskReader(w http.ResponseWriter, r *http.Request, task db.AgentTaskQueue, workspaceID string) bool {
	if !task.ChatSessionID.Valid {
		return true
	}
	if r.Header.Get("X-Actor-Source") == "task_token" && r.Header.Get("X-Task-ID") == uuidToString(task.ID) {
		return true
	}
	session, err := h.Queries.GetChatSessionInWorkspace(r.Context(), db.GetChatSessionInWorkspaceParams{
		ID:          task.ChatSessionID,
		WorkspaceID: parseUUID(workspaceID),
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return false
	}
	if uuidToString(session.CreatorID) != requestUserID(r) {
		writeError(w, http.StatusForbidden, "not your task")
		return false
	}
	return true
}

// GetTaskUsage returns reported usage only; an empty array means unreported.
func (h *Handler) GetTaskUsage(w http.ResponseWriter, r *http.Request) {
	taskID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "taskId"), "task_id")
	if !ok {
		return
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskID)
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	wsID := h.TaskService.ResolveTaskWorkspaceID(r.Context(), task)
	if wsID == "" || wsID != middleware.WorkspaceIDFromContext(r.Context()) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if !h.requireChatTaskReader(w, r, task, wsID) {
		return
	}
	rows, err := h.Queries.GetTaskUsage(r.Context(), task.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get task usage")
		return
	}
	resp := make([]TaskUsageResponse, len(rows))
	for i, row := range rows {
		resp[i] = taskUsageToResponse(row)
	}
	writeJSON(w, http.StatusOK, resp)
}
