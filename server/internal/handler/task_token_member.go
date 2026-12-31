package handler

import (
	"net/http"

	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// taskTokenPeople returns the members behind a task token: the person who asked
// for the task and the token owner. ok is false unless the requester is known
// and both are members of the task's own workspace above general_user.
func (h *Handler) taskTokenPeople(r *http.Request, scope middleware.TaskTokenScope, workspaceID string) (requester, owner db.Member, ok bool) {
	if scope.InitiatorUserID == "" || workspaceID != scope.WorkspaceID {
		return requester, owner, false
	}
	requester, err := h.getWorkspaceMember(r.Context(), scope.InitiatorUserID, workspaceID)
	if err != nil {
		return requester, owner, false
	}
	owner, err = h.getWorkspaceMember(r.Context(), scope.CredentialUserID, workspaceID)
	if err != nil {
		return requester, owner, false
	}
	for _, m := range []db.Member{requester, owner} {
		if role := effectiveMemberRole(m.Role); role != RoleOwner && role != RoleAdmin && role != RoleSuperUser {
			return requester, owner, false
		}
	}
	return requester, owner, true
}

// requireTaskTokenPeople applies allowed to the people behind a task token.
// Other callers pass: their handlers already judge them by their own role.
func (h *Handler) requireTaskTokenPeople(w http.ResponseWriter, r *http.Request, workspaceID, operation string, allowed func(requester, owner db.Member) bool) bool {
	scope, isTask := middleware.TaskTokenScopeFromContext(r.Context())
	if !isTask {
		return true
	}
	requester, owner, ok := h.taskTokenPeople(r, scope, workspaceID)
	ok = ok && (allowed == nil || allowed(requester, owner))
	if !taskTokenDecision(r.Context(), ok, true, operation) {
		writeError(w, http.StatusForbidden, "the task requester does not have permission for this action")
		return false
	}
	return true
}
