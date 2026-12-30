package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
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
			return middleware.TaskTokenAuditOnly(ctx)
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
// history. Agents may hand work to other agents, but only as far as the people
// behind them could: the token owner and, when known, the requester. "system"
// is judged by whoever sent the request; with nobody behind it, it passes.
func (h *Handler) canInvokePrivateAgent(ctx context.Context, agent db.Agent, actorType, actorID, workspaceID string) bool {
	if agent.Visibility != "private" {
		return true
	}
	if actorType != "agent" && actorType != "system" {
		return h.canAccessPrivateAgent(ctx, agent, actorType, actorID, workspaceID)
	}
	scope, ok := middleware.TaskTokenScopeFromContext(ctx)
	if !ok {
		member, ok := middleware.MemberFromContext(ctx)
		return !ok || memberAllowedForPrivateAgent(agent, uuidToString(member.UserID), member.Role)
	}
	users := []string{scope.CredentialUserID}
	if scope.ActsForAnother() {
		users = append(users, scope.InitiatorUserID)
	}
	for _, userID := range users {
		member, err := h.getWorkspaceMember(ctx, userID, workspaceID)
		if err != nil || !memberAllowedForPrivateAgent(agent, userID, member.Role) {
			return false
		}
	}
	return true
}

// canInvokeAssignee applies canInvokePrivateAgent to the agent that runs for an
// issue assignee: the agent itself, or a squad's leader.
func (h *Handler) canInvokeAssignee(ctx context.Context, issue db.Issue, actorType, actorID string) bool {
	agentID := issue.AssigneeID
	switch issue.AssigneeType.String {
	case "agent":
	case "squad":
		squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return errors.Is(err, pgx.ErrNoRows)
		}
		agentID = squad.LeaderID
	default:
		return true
	}
	return h.canInvokeAgentID(ctx, agentID, issue.WorkspaceID, actorType, actorID)
}

func (h *Handler) canInvokeAgentID(ctx context.Context, agentID, workspaceID pgtype.UUID, actorType, actorID string) bool {
	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
	if err != nil {
		// Nothing can run for a missing agent.
		return errors.Is(err, pgx.ErrNoRows)
	}
	return h.canInvokePrivateAgent(ctx, agent, actorType, actorID, uuidToString(workspaceID))
}

// statusChangeStartsAssignee reports whether moving an issue from prev to next
// can start its assignee, either at once or through the stale-todo sweep.
func statusChangeStartsAssignee(prev, next string) bool {
	if prev == next {
		return false
	}
	return next == "todo" || (prev == "backlog" && next != "blocked" && next != "done" && next != "cancelled")
}

const errStartPrivateAgent = "this change would start or redirect a private agent that you cannot use"

// waitingMetadataAllowed reports whether the caller may change a metadata key
// (nil value deletes it). The ownership keys decide who is woken, when, and with
// what text, so while a private agent holds the wait, or would hold it, they are
// reserved for people who may use that agent.
func (h *Handler) waitingMetadataAllowed(r *http.Request, issue db.Issue, key string, value json.RawMessage) bool {
	if !isRequiredWaitingMetadataKey(key) && !strings.HasPrefix(key, "escalation_") {
		return true
	}
	current, _ := parseIssueMetadata(issue.Metadata)["waiting_on"].(string)
	holders := []string{current}
	if key == "waiting_on" && value != nil {
		var next string
		_ = json.Unmarshal(value, &next)
		holders = append(holders, next)
	}
	actorType, actorID := h.resolveActor(r, requestUserID(r), uuidToString(issue.WorkspaceID))
	for _, holder := range holders {
		id, isAgent := strings.CutPrefix(holder, "agent:")
		agentID, err := util.ParseUUID(id)
		if isAgent && err == nil && !h.canInvokeAgentID(r.Context(), agentID, issue.WorkspaceID, actorType, actorID) {
			return false
		}
	}
	return true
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
	if !middleware.TaskTokenAuditOnly(ctx) {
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
	return ok && middleware.TaskTokenAuditOnly(ctx)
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
// to canInvokePrivateAgent. Non-private leaders always pass.
func (h *Handler) canEnqueueSquadLeader(ctx context.Context, leaderID pgtype.UUID, actorType, actorID, workspaceID string) bool {
	agent, err := h.Queries.GetAgent(ctx, leaderID)
	if err != nil {
		return false
	}
	return h.canInvokePrivateAgent(ctx, agent, actorType, actorID, workspaceID)
}
