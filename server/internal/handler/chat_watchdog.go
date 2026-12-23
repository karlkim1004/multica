package handler

import (
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/service"
)

func (h *Handler) ChatWatchdog(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	workspaceID := ctxWorkspaceID(r.Context())
	sessionID := chi.URLParam(r, "sessionId")
	if !slices.Contains(strings.Fields(os.Getenv("MULTICA_CHAT_WATCHDOG_SESSIONS")), sessionID) ||
		r.Header.Get("X-Actor-Source") == "task_token" ||
		r.Header.Get("X-Actor-Source") == "external_relay" ||
		r.Header.Get("X-Agent-ID") != "" {
		writeError(w, http.StatusForbidden, "chat watchdog access denied")
		return
	}
	session, ok := h.gateChatSessionForUser(w, r, userID, workspaceID, sessionID)
	if !ok {
		return
	}
	if session.IsExternalRelay || session.Status != "active" {
		writeError(w, http.StatusForbidden, "chat watchdog access denied")
		return
	}
	task, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "taskId"), "task id")
	if !ok {
		return
	}
	message, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "messageId"), "message id")
	if !ok {
		return
	}
	recover := r.Method == http.MethodPost
	result, err := service.RecoverWatchdogChat(r.Context(), h.TxStarter, session.ID, task, message, recover)
	outcome := result.Status
	if err != nil {
		outcome = "error"
	}
	if recover {
		slog.Info("chat watchdog recovery", "outcome", outcome, "reason", result.Reason, "actor_id", userID,
			"workspace_id", workspaceID, "session_id", sessionID, "task_id", uuidToString(task),
			"message_id", uuidToString(message), "replacement_task_id", result.ReplacementTaskID)
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "chat watchdog query failed")
		return
	}
	writeJSON(w, http.StatusOK, result)
}
