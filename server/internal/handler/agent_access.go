package handler

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// canAccessPrivateAgent gates the four protected surfaces for private
// agents: chat / @-mention dispatch, viewing the agent's history, editing
// configuration, and deletion.
//
// Public agents are unrestricted — the predicate returns true unconditionally.
//
// A task actor is checked against both the runtime credential owner and the
// task initiator. If there is no human initiator, private reads stay on the
// task's own agent only.
//
// For members, the implicit allowed_principals set is computed inline as:
// {agent.owner_id} ∪ workspace owner/admin members. Manual configuration of
// allowed_principals is not exposed in v1; future work can extend this set
// without changing call sites.
func (h *Handler) canAccessPrivateAgent(ctx context.Context, agent db.Agent, actorType, actorID, workspaceID string) bool {
	if agent.Visibility != "private" {
		return true
	}
	if actorType == "agent" {
		if scope, ok := middleware.TaskTokenScopeFromContext(ctx); ok {
			return taskTokenDecision(ctx, h.taskTokenCanReadPrivateAgent(ctx, scope, agent, workspaceID), true, "private_agent.read")
		}
		member, ok := middleware.MemberFromContext(ctx)
		if !ok {
			return middleware.TaskTokenAuditOnly()
		}
		return memberAllowedForPrivateAgent(agent, uuidToString(member.UserID), member.Role)
	}
	if uuidToString(agent.OwnerID) == actorID {
		return true
	}
	member, err := h.getWorkspaceMember(ctx, actorID, workspaceID)
	if err != nil {
		return false
	}
	return roleAllowed(member.Role, "owner", "admin")
}

// canInvokePrivateAgent separates delegation from reading private config or
// history. Agents may hand work to other agents; each target's private data
// remains protected by canAccessPrivateAgent at read surfaces.
func (h *Handler) canInvokePrivateAgent(ctx context.Context, agent db.Agent, actorType, actorID, workspaceID string) bool {
	if agent.Visibility == "private" && actorType == "agent" {
		return true
	}
	return h.canAccessPrivateAgent(ctx, agent, actorType, actorID, workspaceID)
}

// taskTokenCanManageAgent applies write permission as an intersection of the
// credential owner and original requester. Auth middleware keeps X-User-ID as
// a compatibility identity for existing handlers, so agent writes must not
// rely on that single selected identity.
func (h *Handler) taskTokenCanManageAgent(ctx context.Context, agent db.Agent) bool {
	scope, ok := middleware.TaskTokenScopeFromContext(ctx)
	if !ok {
		return false
	}
	if scope.InitiatorUserID == "" {
		return taskTokenDecision(ctx, scope.AgentID == uuidToString(agent.ID), true, "agent.manage")
	}
	allowed := true
	for _, userID := range []string{scope.CredentialUserID, scope.InitiatorUserID} {
		if userID == uuidToString(agent.OwnerID) {
			continue
		}
		member, err := h.getWorkspaceMember(ctx, userID, uuidToString(agent.WorkspaceID))
		if err != nil || !roleAllowed(member.Role, "owner", "admin") {
			allowed = false
			break
		}
	}
	return taskTokenDecision(ctx, allowed, true, "agent.manage")
}

// taskTokenCanReadPrivateAgent is the enforced rule for a private agent's
// settings and history, independent of audit-only mode.
func (h *Handler) taskTokenCanReadPrivateAgent(ctx context.Context, scope middleware.TaskTokenScope, agent db.Agent, workspaceID string) bool {
	if scope.InitiatorUserID == "" {
		return uuidToString(agent.ID) == scope.AgentID
	}
	for _, userID := range []string{scope.CredentialUserID, scope.InitiatorUserID} {
		member, err := h.getWorkspaceMember(ctx, userID, workspaceID)
		if err != nil || !memberAllowedForPrivateAgent(agent, userID, member.Role) {
			return false
		}
	}
	return true
}

// taskTokenDecision resolves a task-token check that has both an enforced rule
// and the answer the server gave before that rule existed. Enforcement returns
// strict. Audit-only returns legacy, never more, and logs the requests that
// enforcement would newly reject.
func taskTokenDecision(ctx context.Context, strict, legacy bool, operation string) bool {
	if !middleware.TaskTokenAuditOnly() {
		return strict
	}
	if legacy && !strict {
		scope, _ := middleware.TaskTokenScopeFromContext(ctx)
		slog.Warn("task token authorization would be denied", "operation", operation, "task_id", scope.TaskID)
	}
	return legacy
}

// taskTokenListUnfiltered reports whether a list should skip the private-agent
// filter for this caller. Enforcement narrows lists but never rejects them, so
// audit-only keeps the full list without logging one line per private agent.
func taskTokenListUnfiltered(ctx context.Context) bool {
	_, ok := middleware.TaskTokenScopeFromContext(ctx)
	return ok && middleware.TaskTokenAuditOnly()
}

// memberAllowedForPrivateAgent is the pure predicate used by both
// canAccessPrivateAgent and the ListAgents filter loop. Caller must have
// already confirmed agent.Visibility == "private".
func memberAllowedForPrivateAgent(agent db.Agent, userID, role string) bool {
	if roleAllowed(role, "owner", "admin") {
		return true
	}
	return uuidToString(agent.OwnerID) == userID
}

// accessibleAgentIDs returns the set of agent IDs in the workspace the actor
// is allowed to see, for use by workspace-wide aggregation endpoints
// (run counts, activity histograms, task snapshots) that need to filter out
// private agents the member can't access. Returns nil and false on error.
func (h *Handler) accessibleAgentIDs(ctx context.Context, workspaceID, actorType, actorID, role string) (map[string]struct{}, bool) {
	wsUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		return nil, false
	}
	agents, err := h.Queries.ListAllAgents(ctx, wsUUID)
	if err != nil {
		return nil, false
	}
	allowed := make(map[string]struct{}, len(agents))
	unfiltered := taskTokenListUnfiltered(ctx)
	for _, a := range agents {
		if a.Visibility == "private" && !unfiltered {
			if !h.canAccessPrivateAgent(ctx, a, actorType, actorID, workspaceID) {
				continue
			}
		}
		allowed[uuidToString(a.ID)] = struct{}{}
	}
	return allowed, true
}

// canEnqueueSquadLeader returns true when the given actor is allowed to
// trigger the squad's private leader. It loads the leader agent and delegates
// to canAccessPrivateAgent. Non-private leaders always pass. System-initiated
// triggers (e.g. github webhooks) pass by treating "system" like "agent".
func (h *Handler) canEnqueueSquadLeader(ctx context.Context, leaderID pgtype.UUID, actorType, actorID, workspaceID string) bool {
	agent, err := h.Queries.GetAgent(ctx, leaderID)
	if err != nil {
		return false
	}
	if actorType == "system" {
		actorType = "agent"
	}
	return h.canInvokePrivateAgent(ctx, agent, actorType, actorID, workspaceID)
}
