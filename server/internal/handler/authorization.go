package handler

import (
	"context"
	"net/http"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ResourceType is a workspace resource governed by member RBAC.
// Keep this list small: endpoint-specific resources are mapped to one of
// these categories by the Stage 2 handlers.
type ResourceType string

const (
	ResourceIssue ResourceType = "issue"
	ResourceSquad ResourceType = "squad"
	ResourceAgent ResourceType = "agent"
)

const (
	RoleOwner       = "owner"
	RoleAdmin       = "admin"
	RoleMember      = "member" // legacy role; policy-equivalent to super_user
	RoleSuperUser   = "super_user"
	RoleGeneralUser = "general_user"

	ActorMember = "member"
	ActorAgent  = "agent"
)

type authorizationActor struct {
	Type string
	ID   string
	Role string
}

type resourceOwner struct {
	CreatorType string
	CreatorID   string
}

func effectiveMemberRole(role string) string {
	if role == RoleMember {
		return RoleSuperUser
	}
	return role
}

// isHumanMember prevents task tokens from inheriting the owning human's role.
// Agent authorization remains deliberately separate from member RBAC.
func isHumanMember(actor authorizationActor) bool {
	return actor.Type == ActorMember && actor.ID != ""
}

func isAdmin(actor authorizationActor) bool {
	if !isHumanMember(actor) {
		return false
	}
	role := effectiveMemberRole(actor.Role)
	return role == RoleOwner || role == RoleAdmin
}

func isOwn(actor authorizationActor, owner resourceOwner) bool {
	return isHumanMember(actor) && owner.CreatorType == ActorMember && owner.CreatorID == actor.ID
}

func canRead(actor authorizationActor, resource ResourceType) bool {
	if !isHumanMember(actor) {
		return false
	}
	if isAdmin(actor) {
		return true
	}
	return effectiveMemberRole(actor.Role) == RoleSuperUser &&
		(resource == ResourceIssue || resource == ResourceAgent || resource == ResourceSquad)
}

func canCreate(actor authorizationActor, resource ResourceType) bool {
	if !isHumanMember(actor) {
		return false
	}
	if isAdmin(actor) || effectiveMemberRole(actor.Role) == RoleSuperUser {
		return true
	}
	return effectiveMemberRole(actor.Role) == RoleGeneralUser && resource == ResourceIssue
}

func canMutate(actor authorizationActor, _ ResourceType, owner resourceOwner) bool {
	if isAdmin(actor) {
		return true
	}
	return effectiveMemberRole(actor.Role) == RoleSuperUser && isOwn(actor, owner)
}

// authorizeResource applies member RBAC to a resource operation. Agent task
// tokens keep their existing, separately-scoped authorization path: they are
// not silently treated as the backing human member.
func (h *Handler) authorizeResource(w http.ResponseWriter, r *http.Request, workspaceID string, resource ResourceType, action string, owner resourceOwner) bool {
	member, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return false
	}
	if h.resourceAllowed(r, workspaceID, member, resource, action, owner) {
		return true
	}
	writeError(w, http.StatusForbidden, "insufficient permissions")
	return false
}

// RestrictGeneralUserWorkspaceRoutes closes the route-level gap between the
// resource handlers. A general_user is deliberately a write-only issue
// submitter: it may create an issue, but may not read or mutate any existing
// workspace resource (including issue-derived endpoints such as comments,
// metadata, labels, subscriptions, reactions, and task actions).
//
// This middleware is installed inside the workspace-membership group. A task
// token working for a general_user is limited to the issue its task is about;
// see generalUserTaskMayUse. Other task tokens keep their own authorization.
func (h *Handler) RestrictGeneralUserWorkspaceRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workspaceID := h.resolveWorkspaceID(r)
		member, ok := h.workspaceMember(w, r, workspaceID)
		if !ok {
			return
		}
		actorType, _ := h.resolveActor(r, requestUserID(r), workspaceID)
		if effectiveMemberRole(member.Role) != RoleGeneralUser {
			next.ServeHTTP(w, r)
			return
		}
		if actorType == ActorAgent {
			if taskTokenDecision(r.Context(), h.generalUserTaskMayUse(r, workspaceID), true, "general_user.route") {
				next.ServeHTTP(w, r)
				return
			}
			writeError(w, http.StatusForbidden, errGeneralUserTask)
			return
		}

		// chi accepts both forms for the collection route.
		if r.Method == http.MethodPost && (r.URL.Path == "/api/issues" || r.URL.Path == "/api/issues/") {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusForbidden, "insufficient permissions")
	})
}

// RestrictGeneralUserWorkspaceList applies the same write-only contract to
// the workspace directory, which has no single workspace context for the
// member middleware to inject. A caller whose memberships are all
// general_user may not enumerate workspaces; callers with an elevated
// membership retain their existing directory access for that workspace.
func (h *Handler) RestrictGeneralUserWorkspaceList(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userID, ok := requireUserID(w, r)
		if !ok {
			return
		}
		userUUID, err := util.ParseUUID(userID)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "user not authenticated")
			return
		}

		workspaceID := h.resolveWorkspaceID(r)
		actorType, _ := h.resolveActor(r, userID, workspaceID)
		if actorType == ActorAgent {
			if h.actsForGeneralUser(r, workspaceID) && !taskTokenDecision(r.Context(), false, true, "general_user.workspaces") {
				writeError(w, http.StatusForbidden, errGeneralUserTask)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		workspaces, err := h.Queries.ListWorkspaces(r.Context(), userUUID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list workspaces")
			return
		}
		if len(workspaces) == 0 {
			next.ServeHTTP(w, r)
			return
		}

		allGeneralUsers := true
		for _, workspace := range workspaces {
			member, err := h.Queries.GetMemberByUserAndWorkspace(r.Context(), db.GetMemberByUserAndWorkspaceParams{
				UserID:      userUUID,
				WorkspaceID: workspace.ID,
			})
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to resolve workspace membership")
				return
			}
			if effectiveMemberRole(member.Role) != RoleGeneralUser {
				allGeneralUsers = false
				break
			}
		}
		if allGeneralUsers {
			writeError(w, http.StatusForbidden, "insufficient permissions")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// resourceAllowed is the side-effect-free form used to preflight batch
// mutations. It lets a handler return a single truthful batch response before
// any rows are changed.
func (h *Handler) resourceAllowed(r *http.Request, workspaceID string, member db.Member, resource ResourceType, action string, owner resourceOwner) bool {
	actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
	if actorType == ActorAgent {
		return true
	}
	actor := authorizationActor{Type: ActorMember, ID: actorID, Role: member.Role}
	allowed := false
	switch action {
	case "read":
		allowed = canRead(actor, resource) || (effectiveMemberRole(actor.Role) == RoleSuperUser && isOwn(actor, owner))
	case "create":
		allowed = canCreate(actor, resource)
	case "mutate":
		allowed = canMutate(actor, resource, owner)
	}
	return allowed
}

// taskTokenPrincipalsCanMutate reports whether every known human behind a task
// token may change a resource owned by owner. It is deliberately not part of
// resourceAllowed: agents keep updating issues their token owner or requester
// did not create, which is how delegated work gets done.
func (h *Handler) taskTokenPrincipalsCanMutate(ctx context.Context, workspaceID string, scope middleware.TaskTokenScope, resource ResourceType, owner resourceOwner) bool {
	userIDs := []string{scope.CredentialUserID}
	if scope.InitiatorUserID != "" && scope.InitiatorUserID != scope.CredentialUserID {
		userIDs = append(userIDs, scope.InitiatorUserID)
	}
	for _, userID := range userIDs {
		member, err := h.getWorkspaceMember(ctx, userID, workspaceID)
		if err != nil || !canMutate(authorizationActor{Type: ActorMember, ID: userID, Role: member.Role}, resource, owner) {
			return false
		}
	}
	return true
}

func memberOwner(member db.Member) resourceOwner {
	return resourceOwner{CreatorType: ActorMember, CreatorID: uuidToString(member.UserID)}
}
