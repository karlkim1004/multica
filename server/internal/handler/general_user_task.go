package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const errGeneralUserTask = "the task requester does not have permission for this action"

// generalUserTaskIssueRoutes is what a task working for a general_user may do
// with the issue it was started on. Everything else in the workspace is closed
// to it, so a new route stays closed until it is added here.
var generalUserTaskIssueRoutes = map[string]bool{
	"GET ":                  true,
	"PUT ":                  true, // fields: generalUserTaskIssueFields
	"GET comments":          true,
	"POST comments":         true,
	"GET attachments":       true,
	"GET metadata":          true,
	"PUT metadata/{key}":    true,
	"DELETE metadata/{key}": true,
	"POST squad-evaluated":  true, // required of every squad leader run
}

// generalUserTaskIssueFields is what such a task may change on that issue:
// progress and handoff, not its text or its place among other issues.
var generalUserTaskIssueFields = map[string]bool{
	"status": true, "assignee_type": true, "assignee_id": true,
	"expected_updated_at": true, "metadata_patch": true,
	"suppress_run": true, "handoff_note": true,
}

// actsForGeneralUser reports whether a task token's X-User-ID, the less
// privileged of its owner and requester, is a general_user. It fails closed
// when the membership cannot be read.
func (h *Handler) actsForGeneralUser(r *http.Request, workspaceID string) bool {
	if _, ok := middleware.TaskTokenScopeFromContext(r.Context()); !ok {
		return false
	}
	member, err := h.getWorkspaceMember(r.Context(), requestUserID(r), workspaceID)
	return err != nil || effectiveMemberRole(member.Role) == RoleGeneralUser
}

// taskTokenIssueID returns the issue the task token's own task is about. The
// result is not Valid for tasks without an issue.
func (h *Handler) taskTokenIssueID(ctx context.Context) pgtype.UUID {
	scope, ok := middleware.TaskTokenScopeFromContext(ctx)
	if !ok {
		return pgtype.UUID{}
	}
	taskID, err := util.ParseUUID(scope.TaskID)
	if err != nil {
		return pgtype.UUID{}
	}
	task, err := h.Queries.GetAgentTask(ctx, taskID)
	if err != nil {
		return pgtype.UUID{}
	}
	return task.IssueID
}

func (h *Handler) isTaskTokenIssue(ctx context.Context, issueID pgtype.UUID) bool {
	own := h.taskTokenIssueID(ctx)
	return own.Valid && issueID == own
}

// attachmentOnTaskTokenIssue reports whether an attachment belongs to the
// task's own issue, directly or through one of its comments.
func (h *Handler) attachmentOnTaskTokenIssue(ctx context.Context, att db.Attachment) bool {
	if att.IssueID.Valid {
		return h.isTaskTokenIssue(ctx, att.IssueID)
	}
	if !att.CommentID.Valid {
		return false
	}
	comment, err := h.Queries.GetComment(ctx, att.CommentID)
	return err == nil && h.isTaskTokenIssue(ctx, comment.IssueID)
}

// requireGeneralUserTaskAttachment guards the download routes, which sit
// outside the workspace middleware.
func (h *Handler) requireGeneralUserTaskAttachment(w http.ResponseWriter, r *http.Request, workspaceID string, att db.Attachment) bool {
	if !h.actsForGeneralUser(r, workspaceID) ||
		taskTokenDecision(r.Context(), h.attachmentOnTaskTokenIssue(r.Context(), att), true, "general_user.download") {
		return true
	}
	writeError(w, http.StatusForbidden, errGeneralUserTask)
	return false
}

// generalUserTaskMayUse is the enforced rule for workspace routes: submit an
// issue, as the general_user can, or work on the task's own issue.
func (h *Handler) generalUserTaskMayUse(r *http.Request, workspaceID string) bool {
	// The path chi routes on, so the id checked here is the id handlers load.
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	if rest, ok := strings.CutPrefix(path, "/api/attachments/"); ok {
		id, _ := strings.CutSuffix(rest, "/content")
		attID, err := util.ParseUUID(id)
		wsID, wsErr := util.ParseUUID(workspaceID)
		if r.Method != http.MethodGet || err != nil || wsErr != nil {
			return false
		}
		att, err := h.Queries.GetAttachment(r.Context(), db.GetAttachmentParams{ID: attID, WorkspaceID: wsID})
		return err == nil && h.attachmentOnTaskTokenIssue(r.Context(), att)
	}
	if path == "/api/issues" || path == "/api/issues/" {
		return r.Method == http.MethodPost
	}
	rest, ok := strings.CutPrefix(path, "/api/issues/")
	if !ok {
		return false
	}
	id, sub, _ := strings.Cut(rest, "/")
	if key, ok := strings.CutPrefix(sub, "metadata/"); ok && key != "" && !strings.Contains(key, "/") {
		sub = "metadata/{key}"
	}
	if !generalUserTaskIssueRoutes[r.Method+" "+sub] {
		return false
	}
	if issue, ok := h.resolveIssueByIdentifier(r.Context(), id, workspaceID); ok {
		return h.isTaskTokenIssue(r.Context(), issue.ID)
	}
	issueID, err := util.ParseUUID(id)
	return err == nil && h.isTaskTokenIssue(r.Context(), issueID)
}

// generalUserTaskFieldsAllowed checks the fields of an issue update.
func (h *Handler) generalUserTaskFieldsAllowed(r *http.Request, workspaceID string, fields map[string]json.RawMessage) bool {
	if !h.actsForGeneralUser(r, workspaceID) {
		return true
	}
	allowed := true
	for field := range fields {
		// encoding/json matches field names without regard to case.
		allowed = allowed && generalUserTaskIssueFields[strings.ToLower(field)]
	}
	return taskTokenDecision(r.Context(), allowed, true, "general_user.issue_fields")
}

// generalUserMayNestUnder reports whether a new issue may name parentID. A
// finished child reports to its parent's assignee, so a general_user may only
// nest under their own issue, and their task only under the task's issue.
func (h *Handler) generalUserMayNestUnder(r *http.Request, workspaceID string, parentID pgtype.UUID) bool {
	if _, isTask := middleware.TaskTokenScopeFromContext(r.Context()); isTask {
		return !h.actsForGeneralUser(r, workspaceID) ||
			taskTokenDecision(r.Context(), h.isTaskTokenIssue(r.Context(), parentID), true, "general_user.parent")
	}
	if !h.isGeneralUserMember(r, workspaceID) {
		return true
	}
	parent, err := h.Queries.GetIssue(r.Context(), parentID)
	return err == nil && uuidToString(parent.WorkspaceID) == workspaceID && createdByRequester(r, parent)
}

// generalUserMaySeeDuplicate reports whether the duplicate-title answer may
// describe the existing issue.
func (h *Handler) generalUserMaySeeDuplicate(r *http.Request, workspaceID string, existing db.Issue) bool {
	if _, isTask := middleware.TaskTokenScopeFromContext(r.Context()); isTask {
		return !h.actsForGeneralUser(r, workspaceID) ||
			taskTokenDecision(r.Context(), h.isTaskTokenIssue(r.Context(), existing.ID), true, "general_user.duplicate")
	}
	return !h.isGeneralUserMember(r, workspaceID) || createdByRequester(r, existing)
}

func (h *Handler) isGeneralUserMember(r *http.Request, workspaceID string) bool {
	member, err := h.getWorkspaceMember(r.Context(), requestUserID(r), workspaceID)
	return err != nil || effectiveMemberRole(member.Role) == RoleGeneralUser
}

func createdByRequester(r *http.Request, issue db.Issue) bool {
	return issue.CreatorType == ActorMember && uuidToString(issue.CreatorID) == requestUserID(r)
}
