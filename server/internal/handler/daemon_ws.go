package handler

import (
	"net/http"
	"strings"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func (h *Handler) DaemonWebSocket(w http.ResponseWriter, r *http.Request) {
	if h.DaemonHub == nil {
		writeError(w, http.StatusServiceUnavailable, "daemon websocket unavailable")
		return
	}

	runtimeIDs := parseRuntimeIDs(r)
	if len(runtimeIDs) == 0 {
		writeError(w, http.StatusBadRequest, "runtime_ids required")
		return
	}

	workspaceIDs := make([]string, 0, len(runtimeIDs))
	seenWorkspaceIDs := make(map[string]struct{}, len(runtimeIDs))
	for _, runtimeID := range runtimeIDs {
		rt, ok := h.requireDaemonRuntimeAccess(w, r, runtimeID)
		if !ok {
			return
		}
		if daemonID := middleware.DaemonIDFromContext(r.Context()); daemonID != "" && rt.DaemonID.Valid && rt.DaemonID.String != daemonID {
			writeError(w, http.StatusNotFound, "runtime not found")
			return
		}
		workspaceID := uuidToString(rt.WorkspaceID)
		if workspaceID != "" {
			if _, ok := seenWorkspaceIDs[workspaceID]; !ok {
				seenWorkspaceIDs[workspaceID] = struct{}{}
				workspaceIDs = append(workspaceIDs, workspaceID)
			}
		}
	}

	primaryWorkspaceID := ""
	if len(workspaceIDs) > 0 {
		primaryWorkspaceID = workspaceIDs[0]
	}

	identity := daemonws.ClientIdentity{
		DaemonID:       middleware.DaemonIDFromContext(r.Context()),
		UserID:         requestUserID(r),
		WorkspaceID:    primaryWorkspaceID,
		WorkspaceIDs:   workspaceIDs,
		RuntimeIDs:     runtimeIDs,
		ClientVersion:  r.Header.Get("X-Client-Version"),
		CredentialHash: daemonCredentialHash(r),
	}
	h.DaemonHub.HandleAuthorizedWebSocket(w, r, identity, func() bool {
		return h.daemonWebSocketAuthorized(r, identity)
	})
}

func (h *Handler) daemonWebSocketAuthorized(r *http.Request, identity daemonws.ClientIdentity) bool {
	ctx := r.Context()
	if identity.CredentialHash == "" {
		return false
	}

	switch middleware.DaemonAuthPathFromContext(ctx) {
	case middleware.DaemonAuthPathJWT:
		revoked, err := h.Queries.IsAuthTokenRevoked(ctx, identity.CredentialHash)
		if err != nil || revoked {
			return false
		}
	case middleware.DaemonAuthPathPAT:
		pat, err := h.Queries.GetPersonalAccessTokenByHash(ctx, identity.CredentialHash)
		if err != nil || pat.IsExternalRelay || uuidToString(pat.UserID) != identity.UserID {
			return false
		}
	case middleware.DaemonAuthPathDaemonToken:
		token, err := h.Queries.GetDaemonTokenByHash(ctx, identity.CredentialHash)
		if err != nil || token.DaemonID != identity.DaemonID ||
			uuidToString(token.WorkspaceID) != middleware.DaemonWorkspaceIDFromContext(ctx) {
			return false
		}
	case middleware.DaemonAuthPathCloudPAT:
		// Fleet owns cloud credential validation. Recheck local membership below.
	default:
		return false
	}

	for _, workspaceID := range identity.WorkspaceIDs {
		if !h.verifyDaemonWorkspaceAccess(r, workspaceID) {
			return false
		}
	}
	return true
}

func daemonCredentialHash(r *http.Request) string {
	const prefix = "Bearer "
	value := r.Header.Get("Authorization")
	if !strings.HasPrefix(value, prefix) {
		return ""
	}
	return auth.HashToken(strings.TrimSpace(strings.TrimPrefix(value, prefix)))
}

func parseRuntimeIDs(r *http.Request) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for _, raw := range r.URL.Query()["runtime_id"] {
		add(raw)
	}
	for _, raw := range r.URL.Query()["runtime_ids"] {
		add(raw)
	}
	return out
}
