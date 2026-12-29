package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// eventAudience says who a realtime event may be delivered to.
type eventAudience int

const (
	// audienceWorkspace: every connection in the workspace room.
	audienceWorkspace eventAudience = iota + 1
	// audiencePersonal: routed by a type-specific listener to one user.
	audiencePersonal
	// audienceChat: only the member who opened the chat.
	audienceChat
	// audienceTask: the workspace, unless the task carries chat content, in
	// which case only the member allowed to read that chat.
	audienceTask
	// audienceDaemon: workspace room, or every connection when unscoped.
	audienceDaemon
)

// eventAudiences classifies every event type. An event that is missing here is
// not delivered at all, and TestEveryEventTypeHasAnAudience fails, so adding a
// type forces a decision about who may see it.
var eventAudiences = map[string]eventAudience{
	protocol.EventIssueCreated:         audienceWorkspace,
	protocol.EventIssueUpdated:         audienceWorkspace,
	protocol.EventIssueDeleted:         audienceWorkspace,
	protocol.EventIssueMetadataChanged: audienceWorkspace,

	protocol.EventCommentCreated:       audienceWorkspace,
	protocol.EventCommentUpdated:       audienceWorkspace,
	protocol.EventCommentDeleted:       audienceWorkspace,
	protocol.EventCommentResolved:      audienceWorkspace,
	protocol.EventCommentUnresolved:    audienceWorkspace,
	protocol.EventReactionAdded:        audienceWorkspace,
	protocol.EventReactionRemoved:      audienceWorkspace,
	protocol.EventIssueReactionAdded:   audienceWorkspace,
	protocol.EventIssueReactionRemoved: audienceWorkspace,

	protocol.EventAgentStatus:   audienceWorkspace,
	protocol.EventAgentCreated:  audienceWorkspace,
	protocol.EventAgentArchived: audienceWorkspace,
	protocol.EventAgentRestored: audienceWorkspace,

	protocol.EventTaskQueued:                audienceTask,
	protocol.EventTaskDispatch:              audienceTask,
	protocol.EventTaskRunning:               audienceTask,
	protocol.EventTaskWaitingLocalDirectory: audienceTask,
	protocol.EventTaskProgress:              audienceTask,
	protocol.EventTaskCompleted:             audienceTask,
	protocol.EventTaskFailed:                audienceTask,
	protocol.EventTaskMessage:               audienceTask,
	protocol.EventTaskCancelled:             audienceTask,
	protocol.EventTaskActivity:              audienceWorkspace,

	protocol.EventInboxNew:           audiencePersonal,
	protocol.EventInboxRead:          audiencePersonal,
	protocol.EventInboxArchived:      audiencePersonal,
	protocol.EventInboxBatchRead:     audiencePersonal,
	protocol.EventInboxBatchArchived: audiencePersonal,

	protocol.EventWorkspaceUpdated: audienceWorkspace,
	protocol.EventWorkspaceDeleted: audienceWorkspace,

	protocol.EventMemberAdded:   audienceWorkspace,
	protocol.EventMemberUpdated: audienceWorkspace,
	protocol.EventMemberRemoved: audienceWorkspace,

	protocol.EventSubscriberAdded:   audienceWorkspace,
	protocol.EventSubscriberRemoved: audienceWorkspace,

	protocol.EventActivityCreated: audienceWorkspace,

	protocol.EventSkillCreated: audienceWorkspace,
	protocol.EventSkillUpdated: audienceWorkspace,
	protocol.EventSkillDeleted: audienceWorkspace,

	protocol.EventChatMessage:        audienceChat,
	protocol.EventChatDone:           audienceChat,
	protocol.EventChatSessionRead:    audienceChat,
	protocol.EventChatSessionDeleted: audienceChat,
	protocol.EventChatSessionUpdated: audienceChat,

	protocol.EventProjectCreated:         audienceWorkspace,
	protocol.EventProjectUpdated:         audienceWorkspace,
	protocol.EventProjectDeleted:         audienceWorkspace,
	protocol.EventProjectResourceCreated: audienceWorkspace,
	protocol.EventProjectResourceUpdated: audienceWorkspace,
	protocol.EventProjectResourceDeleted: audienceWorkspace,

	protocol.EventLabelCreated:       audienceWorkspace,
	protocol.EventLabelUpdated:       audienceWorkspace,
	protocol.EventLabelDeleted:       audienceWorkspace,
	protocol.EventIssueLabelsChanged: audienceWorkspace,

	protocol.EventPinCreated:   audienceWorkspace,
	protocol.EventPinDeleted:   audienceWorkspace,
	protocol.EventPinReordered: audienceWorkspace,

	protocol.EventInvitationCreated:  audiencePersonal,
	protocol.EventInvitationAccepted: audienceWorkspace,
	protocol.EventInvitationDeclined: audienceWorkspace,
	protocol.EventInvitationRevoked:  audiencePersonal,

	protocol.EventAutopilotCreated:  audienceWorkspace,
	protocol.EventAutopilotUpdated:  audienceWorkspace,
	protocol.EventAutopilotDeleted:  audienceWorkspace,
	protocol.EventAutopilotRunStart: audienceWorkspace,
	protocol.EventAutopilotRunDone:  audienceWorkspace,

	protocol.EventSquadCreated: audienceWorkspace,
	protocol.EventSquadUpdated: audienceWorkspace,
	protocol.EventSquadDeleted: audienceWorkspace,

	protocol.EventDaemonHeartbeat:              audienceDaemon,
	protocol.EventDaemonHeartbeatAck:           audienceDaemon,
	protocol.EventDaemonRegister:               audienceDaemon,
	protocol.EventDaemonTaskAvailable:          audienceDaemon,
	protocol.EventDaemonRuntimeProfilesChanged: audienceDaemon,

	protocol.EventGitHubInstallationCreated: audienceWorkspace,
	protocol.EventGitHubInstallationDeleted: audienceWorkspace,
	protocol.EventPullRequestLinked:         audienceWorkspace,
	protocol.EventPullRequestUpdated:        audienceWorkspace,
	protocol.EventPullRequestUnlinked:       audienceWorkspace,

	protocol.EventLarkInstallationCreated: audienceWorkspace,
	protocol.EventLarkInstallationRevoked: audienceWorkspace,
}

// audienceQuerier is the subset of db.Queries needed to find the reader of a
// chat or task. Declared as an interface so listener tests need no database.
type audienceQuerier interface {
	ListTaskAudiences(ctx context.Context, taskIds []pgtype.UUID) ([]db.ListTaskAudiencesRow, error)
	GetChatSessionReader(ctx context.Context, id pgtype.UUID) (pgtype.UUID, error)
}

// audienceLookupTimeout bounds the lookup: the bus is synchronous, so a stuck
// query would otherwise hold up the request that published the event.
const audienceLookupTimeout = 5 * time.Second

// chatEventReader returns the only user who may receive a chat event, or ""
// when that cannot be established.
func chatEventReader(q audienceQuerier, e events.Event) string {
	if e.RecipientUserID != "" {
		return e.RecipientUserID
	}
	sessionID, err := util.ParseUUID(e.ChatSessionID)
	if err != nil {
		slog.Error("chat event dropped: no chat session", "event_type", e.Type)
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), audienceLookupTimeout)
	defer cancel()
	reader, err := q.GetChatSessionReader(ctx, sessionID)
	if err != nil {
		slog.Warn("chat event dropped: reader lookup failed", "event_type", e.Type, "chat_session_id", e.ChatSessionID, "error", err)
		return ""
	}
	return util.UUIDToString(reader)
}

// taskEventReader reports whether a task event is restricted to one reader and
// who that is. Anything unresolved is restricted with no reader.
func taskEventReader(q audienceQuerier, e events.Event) (restricted bool, readerID string) {
	if e.RecipientUserID != "" {
		return true, e.RecipientUserID
	}
	taskID, err := util.ParseUUID(e.TaskID)
	if err != nil {
		slog.Error("task event withheld: no task id", "event_type", e.Type)
		return true, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), audienceLookupTimeout)
	defer cancel()
	rows, err := q.ListTaskAudiences(ctx, []pgtype.UUID{taskID})
	if err != nil || len(rows) != 1 {
		slog.Warn("task event withheld: audience lookup failed", "event_type", e.Type, "task_id", e.TaskID, "error", err)
		return true, ""
	}
	return rows[0].Restricted, util.UUIDToString(rows[0].ReaderID)
}
