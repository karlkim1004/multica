package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issueguard"
	"github.com/multica-ai/multica/server/internal/issueposition"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// IssueService is the single service-layer entry point for creating issues.
// Both the HTTP `POST /issues` handler and the future Lark `/issue` command
// call into Create so that duplicate guard, issue numbering, attachment
// linking, broadcast, analytics, and agent/squad enqueue stay aligned. The
// service deliberately does NOT depend on http.Request — callers parse
// their own transport and pass a fully-resolved IssueCreateParams.
type IssueService struct {
	Queries   *db.Queries
	TxStarter TxStarter
	Bus       *events.Bus
	Analytics analytics.Client
	// Metrics is the shared business-metrics collector. Wired by
	// cmd/server/router.go after construction; nil in tests / self-hosted
	// without the metrics listener — obsmetrics.RecordEvent treats a nil
	// Metrics as "PostHog only", so leaving it unset is safe.
	Metrics       *obsmetrics.BusinessMetrics
	TaskService   *TaskService
	WorkerPool    *WorkerPoolService
	poolSweepMu   sync.Mutex
	nextPoolSweep map[pgtype.UUID]time.Time
}

const (
	defaultPoolStaleAfter = 6 * time.Hour
	poolSweepInterval     = time.Minute
)

func poolStaleAfter() time.Duration {
	if raw := os.Getenv("MULTICA_POOL_STALE_AFTER"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
		slog.Warn("pool dispatch: invalid stale threshold; using default", "value", raw, "default", defaultPoolStaleAfter)
	}
	return defaultPoolStaleAfter
}

func poolDispatchMax() int {
	if raw := os.Getenv("MULTICA_POOL_DISPATCH_MAX"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
		slog.Warn("pool dispatch: invalid batch limit; using default", "value", raw, "default", 3)
	}
	return 3
}

// poolIssueMayDispatch keeps a persisted wait owner authoritative even when a
// legacy issue still happens to be labelled todo. Only an agent-owned wait is
// eligible for recovery; ceo/external/event waits require an outside action.
func poolIssueMayDispatch(metadata []byte) bool {
	if len(metadata) == 0 {
		return true
	}
	var values map[string]any
	if err := json.Unmarshal(metadata, &values); err != nil {
		return false
	}
	waitingOn, ok := values["waiting_on"].(string)
	return !ok || strings.HasPrefix(waitingOn, "agent:")
}

// poolOutcomeBlocksRecovery prevents the stale sweep from bypassing the
// non-retryable authentication policy by creating fresh attempt=1 tasks.
// Reclassify legacy unknown errors without rewriting historical records.
func poolOutcomeBlocksRecovery(task db.AgentTaskQueue, agent db.Agent) bool {
	if task.AgentID != agent.ID || task.RuntimeID != agent.RuntimeID || task.Status != "failed" {
		return false
	}
	reason := task.FailureReason.String
	if reason == "" || reason == "agent_error" || reason == taskfailure.ReasonAgentUnknown.String() {
		reason = taskfailure.Classify(task.Error.String).String()
	}
	return reason == taskfailure.ReasonAgentProviderAuthOrAccess.String()
}

func poolFailuresBlockRecovery(tasks []db.AgentTaskQueue, agent db.Agent) bool {
	for _, task := range tasks {
		if poolOutcomeBlocksRecovery(task, agent) {
			return true
		}
	}
	return false
}

// claimPoolSweepSlot limits recovery scans per workspace. The dispatcher
// visits every workspace in one pass, so a single global cooldown would let
// the first row suppress every subsequent workspace.
func (s *IssueService) claimPoolSweepSlot(workspaceID pgtype.UUID, now time.Time) bool {
	s.poolSweepMu.Lock()
	defer s.poolSweepMu.Unlock()
	if s.nextPoolSweep == nil {
		s.nextPoolSweep = make(map[pgtype.UUID]time.Time)
	}
	if now.Before(s.nextPoolSweep[workspaceID]) {
		return false
	}
	s.nextPoolSweep[workspaceID] = now.Add(poolSweepInterval)
	return true
}

// SweepStaleAssigned re-wakes a directly assigned idle agent only after its
// todo issue has been untouched for the configured threshold. It never
// considers blocked work: waiting_on remains a routing signal, not permission
// to repeat a known blocker. The expiring issue lease serializes competing
// heartbeat requests and makes a crashed dispatcher recoverable.
func (s *IssueService) SweepStaleAssigned(ctx context.Context, workspaceID pgtype.UUID) {
	if s.TaskService == nil || s.WorkerPool == nil {
		return
	}
	if !s.claimPoolSweepSlot(workspaceID, time.Now()) {
		return
	}

	cutoff := time.Now().Add(-poolStaleAfter())
	dispatched := 0
	// Review ownership is not yet encoded in the data model; only todo is safe
	// to resume automatically. blocked and in_review remain explicit routing.
	for _, status := range []string{"todo"} {
		issues, err := s.Queries.ListIssues(ctx, db.ListIssuesParams{
			WorkspaceID: workspaceID, Limit: 100, Status: pgtype.Text{String: status, Valid: true},
		})
		if err != nil {
			slog.Warn("pool dispatch: stale sweep list failed", "workspace_id", util.UUIDToString(workspaceID), "status", status, "error", err)
			return
		}
		for _, candidate := range issues {
			if candidate.AssigneeType.String != "agent" || !candidate.AssigneeID.Valid || !candidate.UpdatedAt.Valid || candidate.UpdatedAt.Time.After(cutoff) || !poolIssueMayDispatch(candidate.Metadata) {
				continue
			}
			agent, err := s.Queries.GetAgent(ctx, candidate.AssigneeID)
			if err != nil || agent.Status != "idle" || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
				continue
			}
			initiator, ok := s.TaskService.RecoveryInitiator(ctx, candidate.ID, candidate.CreatorType, candidate.CreatorID, agent)
			if !ok {
				continue
			}
			active, err := s.Queries.HasActiveTaskForIssue(ctx, candidate.ID)
			if err != nil || active {
				continue
			}
			if err := s.WorkerPool.AcquireIssueLock(ctx, workspaceID, candidate.ID, agent.ID); err != nil {
				continue
			}
			// Re-read after leasing so an assignment/status update that raced the
			// scan cannot be revived by this sweep.
			issue, getErr := s.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: candidate.ID, WorkspaceID: workspaceID})
			if getErr == nil && issue.Status == status && issue.AssigneeType.String == "agent" && issue.AssigneeID == agent.ID && issue.UpdatedAt.Valid && !issue.UpdatedAt.Time.After(cutoff) && poolIssueMayDispatch(issue.Metadata) {
				completed, completedErr := s.Queries.HasCompletedTaskForIssueSince(ctx, db.HasCompletedTaskForIssueSinceParams{
					IssueID: issue.ID, AgentID: agent.ID, CompletedAt: issue.UpdatedAt,
				})
				if completedErr != nil {
					slog.Warn("pool dispatch: check recent completion failed; suppressing requeue", "issue_id", util.UUIDToString(issue.ID), "worker_id", util.UUIDToString(agent.ID), "error", completedErr)
					_ = s.WorkerPool.ReleaseIssueLock(ctx, workspaceID, candidate.ID, agent.ID)
					continue
				}
				if completed {
					_ = s.WorkerPool.ReleaseIssueLock(ctx, workspaceID, candidate.ID, agent.ID)
					continue
				}
				failures, outcomeErr := s.Queries.ListAgentRuntimeFailuresSinceSuccess(ctx, db.ListAgentRuntimeFailuresSinceSuccessParams{
					WorkspaceID: workspaceID, AgentID: agent.ID, RuntimeID: agent.RuntimeID,
				})
				if outcomeErr != nil || poolFailuresBlockRecovery(failures, agent) {
					_ = s.WorkerPool.ReleaseIssueLock(ctx, workspaceID, candidate.ID, agent.ID)
					continue
				}
				active, activeErr := s.Queries.HasActiveTaskForIssue(ctx, issue.ID)
				if activeErr == nil && !active {
					if _, enqueueErr := s.TaskService.EnqueueTaskForIssueWithInitiator(ctx, issue, initiator); enqueueErr == nil {
						dispatched++
						slog.Info("pool dispatch: stale assigned issue requeued", "issue_id", util.UUIDToString(issue.ID), "worker_id", util.UUIDToString(agent.ID), "runtime_id", util.UUIDToString(agent.RuntimeID), "status", status, "stale_after", poolStaleAfter().String())
					}
				}
			}
			_ = s.WorkerPool.ReleaseIssueLock(ctx, workspaceID, candidate.ID, agent.ID)
			if dispatched >= poolDispatchMax() {
				return
			}
		}
	}
}

func NewIssueService(q *db.Queries, tx TxStarter, bus *events.Bus, ac analytics.Client, ts *TaskService) *IssueService {
	return &IssueService{
		Queries:     q,
		TxStarter:   tx,
		Bus:         bus,
		Analytics:   ac,
		TaskService: ts,
		WorkerPool:  NewWorkerPoolService(q),
	}
}

// IssueCreateParams carries the already-validated, already-resolved inputs
// to IssueService.Create. The handler owns the parsing step that turns its
// request payload into this struct; the service stays transport-agnostic.
type IssueCreateParams struct {
	WorkspaceID    pgtype.UUID
	Title          string
	Description    pgtype.Text
	Status         string
	Priority       string
	AssigneeType   pgtype.Text
	AssigneeID     pgtype.UUID
	CreatorType    string // "agent" or "member"
	CreatorID      pgtype.UUID
	ParentIssueID  pgtype.UUID
	ProjectID      pgtype.UUID
	StartDate      pgtype.Date
	DueDate        pgtype.Date
	OriginType     pgtype.Text
	OriginID       pgtype.UUID
	AttachmentIDs  []pgtype.UUID
	AllowDuplicate bool
	// PoolDispatch opts this unassigned todo into automatic worker-pool claim.
	// It is explicit so ordinary backlog grooming never changes ownership.
	PoolDispatch bool
	// Stage groups this issue into an ordered barrier group under its parent
	// (NULL = unstaged). See issue_child_done.go for the staged-barrier wake.
	Stage pgtype.Int4
}

// IssueCreateOpts groups optional knobs for IssueService.Create. Most
// callers leave it zero-valued.
type IssueCreateOpts struct {
	// BroadcastPayload, if non-nil, is invoked after the issue row is
	// created and attachments are linked. Its return value is sent as
	// the EventIssueCreated payload via the event bus. The HTTP handler
	// uses this hook to inject its IssueResponse without forcing this
	// package to depend on handler-layer types. If nil, the service
	// emits a minimal `{"issue_id": <uuid>}` payload — enough for cache
	// invalidation, but front-ends that expect the full response shape
	// must provide BroadcastPayload.
	BroadcastPayload func(issue db.Issue, attachments []db.Attachment) map[string]any

	// ActorID overrides the actor ID used for broadcast + analytics
	// when it differs from the creator on the row. Agent-created issues
	// use the agent UUID here (the creator_id column is the daemon
	// owner). Empty falls back to CreatorID.
	ActorID string

	// AnalyticsAgentID is the agent associated with the issue for
	// analytics purposes (assignee agent or, for agent-created issues,
	// the creator agent). Resolved by the caller because it depends on
	// transport context.
	AnalyticsAgentID string

	// Platform tags the IssueCreated analytics + business-metrics event
	// with the client surface the request came in on (web / desktop /
	// daemon / lark / autopilot). Derived from middleware's client
	// metadata at the handler layer.
	Platform string

	// InitiatorUserID preserves the human who caused this creation through a
	// task-token delegation. InitiatorProvided distinguishes an explicit NULL
	// requester from older service callers that still derive from issue creator.
	InitiatorUserID   pgtype.UUID
	InitiatorProvided bool
}

// ErrActiveDuplicate signals that the duplicate guard found an active
// issue with the same (workspace, project, parent, title) tuple and
// AllowDuplicate was false. The IssueCreateResult.DuplicateIssue field is
// populated when this error is returned so callers can render the
// conflict (HTTP 409, Lark card, etc.).
var ErrActiveDuplicate = errors.New("active duplicate issue exists")

// ErrParentIssueNotFound signals that the supplied ParentIssueID does
// not exist in the issue's workspace. The service refuses to create
// orphaned or cross-workspace child issues; callers translate this into
// their transport's 400 / Lark card error.
var ErrParentIssueNotFound = errors.New("parent issue not found in this workspace")

// ErrProjectNotFound signals that the supplied ProjectID does not exist
// in the issue's workspace. Cross-workspace project IDs are rejected
// here so every create entry (HTTP `POST /issues`, Lark `/issue`, future
// MCP / API key callers) enforces the same workspace boundary without
// having to remember it. Callers translate this into 400.
var ErrProjectNotFound = errors.New("project not found in this workspace")

// IssueCreateResult is the typed return from IssueService.Create.
//
//   - On the happy path: Issue is the new row, Attachments lists the
//     linked attachments (may be empty), DuplicateIssue is nil.
//   - On ErrActiveDuplicate: DuplicateIssue is the row that blocked the
//     create; Issue and Attachments are zero.
type IssueCreateResult struct {
	Issue          db.Issue
	Attachments    []db.Attachment
	DuplicateIssue *db.Issue
}

// Create runs the full issue-creation pipeline atomically end-to-end:
//
//  1. Begin transaction.
//  2. Resolve & validate parent / project belong to the same workspace.
//  3. Lock & check the duplicate guard.
//  4. Increment the workspace issue counter.
//  5. Insert the issue row (with optional origin stamping).
//  6. Commit.
//  7. Link any pre-uploaded attachments (post-commit, idempotent).
//  8. Publish EventIssueCreated to the bus (payload via opts.BroadcastPayload).
//  9. Capture the IssueCreated analytics event.
//  10. Enqueue an agent task or trigger the squad leader when the issue is
//     assigned and not in `backlog`.
//
// Validation that lives in the service (parent existence, project
// workspace membership, parent → project back-fill) is enforced here so
// every create entry — HTTP `POST /issues`, Lark `/issue`, future
// MCP/API-key callers — shares the same workspace boundary semantics.
// Caller-owned validation is limited to transport-shaped checks: title
// required, RFC3339 date format, assignee pair sanity.
func (s *IssueService) Create(ctx context.Context, p IssueCreateParams, opts IssueCreateOpts) (IssueCreateResult, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return IssueCreateResult{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := s.Queries.WithTx(tx)

	// Resolve and validate parent / project before reading from the
	// duplicate guard so a forged parent or project ID is rejected
	// before we touch the issue counter. Both checks scope by
	// WorkspaceID — there is no path from this service to a row in a
	// foreign workspace.
	projectID := p.ProjectID
	if p.ParentIssueID.Valid {
		parent, err := qtx.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
			ID:          p.ParentIssueID,
			WorkspaceID: p.WorkspaceID,
		})
		if err != nil || !parent.ID.Valid {
			return IssueCreateResult{}, ErrParentIssueNotFound
		}
		// Back-fill project from parent when the caller did not pin
		// one explicitly. Matches the long-standing HTTP behavior: a
		// sub-issue inherits its parent's project unless overridden.
		if !projectID.Valid {
			projectID = parent.ProjectID
		}
	}
	if projectID.Valid {
		if _, err := qtx.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{
			ID:          projectID,
			WorkspaceID: p.WorkspaceID,
		}); err != nil {
			return IssueCreateResult{}, ErrProjectNotFound
		}
	}

	duplicate, found, err := issueguard.LockAndFindActiveDuplicate(ctx, qtx, p.WorkspaceID, projectID, p.ParentIssueID, p.Title, p.AllowDuplicate)
	if err != nil {
		return IssueCreateResult{}, fmt.Errorf("duplicate guard: %w", err)
	}
	if found {
		dup := duplicate
		return IssueCreateResult{DuplicateIssue: &dup}, ErrActiveDuplicate
	}

	issueNumber, err := qtx.IncrementIssueCounter(ctx, p.WorkspaceID)
	if err != nil {
		return IssueCreateResult{}, fmt.Errorf("increment counter: %w", err)
	}

	// New issues sort to the top of their (workspace, status) column for
	// manual ordering. Computed inside the tx, after IncrementIssueCounter
	// has already taken the workspace row lock, so two concurrent creates
	// in the same workspace see each other's positions and don't both
	// land on the same min-1 slot. Concurrent manual reorder via
	// UpdateIssue(position) does NOT take this lock, so a create racing
	// a reorder is still allowed to collide on position — manual ordering
	// is best-effort and the UI tolerates equal positions by falling back
	// to the secondary ORDER BY key.
	newPosition, err := issueposition.NextTopPosition(ctx, tx, p.WorkspaceID, p.Status)
	if err != nil {
		return IssueCreateResult{}, fmt.Errorf("next top position: %w", err)
	}

	var issue db.Issue
	if p.OriginType.Valid {
		issue, err = qtx.CreateIssueWithOrigin(ctx, db.CreateIssueWithOriginParams{
			WorkspaceID:   p.WorkspaceID,
			Title:         p.Title,
			Description:   p.Description,
			Status:        p.Status,
			Priority:      p.Priority,
			AssigneeType:  p.AssigneeType,
			AssigneeID:    p.AssigneeID,
			CreatorType:   p.CreatorType,
			CreatorID:     p.CreatorID,
			ParentIssueID: p.ParentIssueID,
			Position:      newPosition,
			StartDate:     p.StartDate,
			DueDate:       p.DueDate,
			Number:        issueNumber,
			ProjectID:     projectID,
			OriginType:    p.OriginType,
			OriginID:      p.OriginID,
			Stage:         p.Stage,
		})
	} else {
		issue, err = qtx.CreateIssue(ctx, db.CreateIssueParams{
			WorkspaceID:   p.WorkspaceID,
			Title:         p.Title,
			Description:   p.Description,
			Status:        p.Status,
			Priority:      p.Priority,
			AssigneeType:  p.AssigneeType,
			AssigneeID:    p.AssigneeID,
			CreatorType:   p.CreatorType,
			CreatorID:     p.CreatorID,
			ParentIssueID: p.ParentIssueID,
			Position:      newPosition,
			StartDate:     p.StartDate,
			DueDate:       p.DueDate,
			Number:        issueNumber,
			ProjectID:     projectID,
			Stage:         p.Stage,
		})
	}
	if err != nil {
		return IssueCreateResult{}, fmt.Errorf("create issue: %w", err)
	}
	if err := recordIssueRequester(ctx, qtx, issue, opts.InitiatorUserID); err != nil {
		return IssueCreateResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return IssueCreateResult{}, fmt.Errorf("commit: %w", err)
	}

	attachments := s.linkAttachments(ctx, issue, p.AttachmentIDs)

	actorID := opts.ActorID
	if actorID == "" {
		actorID = util.UUIDToString(issue.CreatorID)
	}

	s.publishIssueCreated(issue, attachments, p.CreatorType, actorID, opts)
	s.captureCreatedAnalytics(issue, p.CreatorType, actorID, opts)
	initiator := opts.InitiatorUserID
	if !opts.InitiatorProvided && p.CreatorType == "member" {
		initiator = issue.CreatorID
	}
	s.maybeEnqueueOnAssign(ctx, issue, initiator)
	// A todo without an explicit owner enters the worker pool. The claim is
	// atomic, so two simultaneous creates/pool ticks cannot assign the same
	// issue twice. Explicit assignment continues to take precedence.
	if p.PoolDispatch {
		s.dispatchUnassignedTodo(ctx, issue, initiator)
	}

	return IssueCreateResult{Issue: issue, Attachments: attachments}, nil
}

// dispatchUnassignedTodo assigns one newly-created unassigned todo to an
// already-idle worker on the same workspace and wakes its runtime through the
// normal task queue. It intentionally never repurposes a working/offline
// worker; overload handling belongs to the clone policy, not this fast path.
func (s *IssueService) dispatchUnassignedTodo(ctx context.Context, issue db.Issue, initiator pgtype.UUID) {
	if issue.Status != "todo" || issue.AssigneeID.Valid || issue.AssigneeType.Valid || s.TaskService == nil {
		return
	}
	agents, err := s.Queries.ListAgents(ctx, issue.WorkspaceID)
	if err != nil {
		slog.Warn("pool dispatch: list workers failed", "workspace_id", util.UUIDToString(issue.WorkspaceID), "error", err)
		return
	}
	for _, worker := range agents {
		if worker.Status != "idle" || !worker.RuntimeID.Valid {
			continue
		}
		if s.TaskService.checkInitiatorMayRun(ctx, worker, initiator) != nil {
			continue
		}
		claimed, err := s.Queries.ClaimUnassignedTodoIssueForAgent(ctx, db.ClaimUnassignedTodoIssueForAgentParams{
			IssueID:     issue.ID,
			WorkspaceID: issue.WorkspaceID,
			AssigneeID:  worker.ID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			slog.Warn("pool dispatch: claim failed", "workspace_id", util.UUIDToString(issue.WorkspaceID), "worker_id", util.UUIDToString(worker.ID), "error", err)
			return
		}
		if _, err := s.TaskService.EnqueueTaskForIssueWithInitiator(ctx, claimed, initiator); err != nil {
			slog.Error("pool dispatch: enqueue failed", "issue_id", util.UUIDToString(claimed.ID), "worker_id", util.UUIDToString(worker.ID), "error", err)
			return
		}
		slog.Info("pool dispatch: unassigned todo claimed", "issue_id", util.UUIDToString(claimed.ID), "worker_id", util.UUIDToString(worker.ID), "runtime_id", util.UUIDToString(worker.RuntimeID))
		return
	}
	// Every ready worker is busy. Clone the overloaded persona onto a distinct
	// compatible online runtime, then use the same atomic claim and task queue
	// path as idle dispatch. No normal todo is ever considered: this method is
	// called only for an explicit pool_dispatch request.
	s.dispatchOverloadClone(ctx, issue, initiator)
}

func (s *IssueService) dispatchOverloadClone(ctx context.Context, issue db.Issue, initiator pgtype.UUID) {
	if s.WorkerPool == nil {
		return
	}
	source, err := s.Queries.FindOverloadedAgentForPool(ctx, issue.WorkspaceID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("pool clone: find overload failed", "error", err)
		}
		return
	}
	if s.TaskService.checkInitiatorMayRun(ctx, source, initiator) != nil {
		return
	}
	target, err := s.Queries.FindCloneTargetRuntimeForAgent(ctx, source.ID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("pool clone: find target failed", "error", err)
		}
		return
	}
	clone, err := s.WorkerPool.ClonePersonaToRuntime(ctx, source.ID, issue.WorkspaceID, target.ID)
	if err != nil {
		slog.Warn("pool clone: create failed", "error", err)
		return
	}
	claimed, err := s.Queries.ClaimUnassignedTodoIssueForAgent(ctx, db.ClaimUnassignedTodoIssueForAgentParams{IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, AssigneeID: clone.ID})
	if err == nil {
		_, err = s.TaskService.EnqueueTaskForIssueWithInitiator(ctx, claimed, initiator)
	}
	if err == nil {
		slog.Info("pool clone: dispatched", "issue_id", util.UUIDToString(claimed.ID), "source_agent_id", util.UUIDToString(source.ID), "clone_agent_id", util.UUIDToString(clone.ID), "runtime_id", util.UUIDToString(target.ID))
		return
	}
	// Compensate only resources this dispatch created. The conditional unclaim
	// prevents a late retry from removing somebody else's assignment.
	if !errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("pool clone: dispatch failed; compensating", "error", err)
	}
	if claimed.ID.Valid {
		_, _ = s.Queries.UnclaimTodoIssueForPoolAgent(ctx, db.UnclaimTodoIssueForPoolAgentParams{ID: claimed.ID, AssigneeID: clone.ID})
	}
	_ = s.Queries.ArchivePoolClone(ctx, clone.ID)
}

// linkAttachments links the given attachment IDs to the newly created
// issue and returns the re-fetched attachment rows so callers can build
// their response without a second query. Errors are logged and swallowed
// — attachment linking is a best-effort post-commit step, and a stale
// attachment row doesn't justify failing the whole create.
func (s *IssueService) linkAttachments(ctx context.Context, issue db.Issue, ids []pgtype.UUID) []db.Attachment {
	if len(ids) == 0 {
		return nil
	}
	if err := s.Queries.LinkAttachmentsToIssue(ctx, db.LinkAttachmentsToIssueParams{
		IssueID:     issue.ID,
		WorkspaceID: issue.WorkspaceID,
		Column3:     ids,
	}); err != nil {
		slog.Error("failed to link attachments to issue",
			"issue_id", util.UUIDToString(issue.ID),
			"error", err)
		return nil
	}
	list, err := s.Queries.ListAttachmentsByIssue(ctx, db.ListAttachmentsByIssueParams{
		IssueID:     issue.ID,
		WorkspaceID: issue.WorkspaceID,
	})
	if err != nil {
		slog.Warn("failed to list attachments for new issue",
			"issue_id", util.UUIDToString(issue.ID),
			"error", err)
		return nil
	}
	return list
}

func (s *IssueService) publishIssueCreated(issue db.Issue, attachments []db.Attachment, creatorType, actorID string, opts IssueCreateOpts) {
	if s.Bus == nil {
		return
	}
	var payload map[string]any
	if opts.BroadcastPayload != nil {
		payload = opts.BroadcastPayload(issue, attachments)
	} else {
		// Minimal fallback so cache invalidations still fire even if the
		// caller forgot to supply a builder. Front-ends that expect the
		// full IssueResponse must pass BroadcastPayload.
		payload = map[string]any{"issue_id": util.UUIDToString(issue.ID)}
	}
	s.Bus.Publish(events.Event{
		Type:        protocol.EventIssueCreated,
		WorkspaceID: util.UUIDToString(issue.WorkspaceID),
		ActorType:   creatorType,
		ActorID:     actorID,
		Payload:     payload,
	})
}

func (s *IssueService) captureCreatedAnalytics(issue db.Issue, creatorType, actorID string, opts IssueCreateOpts) {
	if s.Analytics == nil {
		return
	}
	source, taskID, autopilotRunID := classifyOrigin(issue, opts)
	analyticsActorID := actorID
	if creatorType == "agent" {
		analyticsActorID = "agent:" + actorID
	}
	obsmetrics.RecordEvent(s.Analytics, s.Metrics, analytics.IssueCreated(
		analyticsActorID,
		util.UUIDToString(issue.WorkspaceID),
		util.UUIDToString(issue.ID),
		opts.AnalyticsAgentID,
		taskID,
		autopilotRunID,
		source,
		opts.Platform,
	))
}

// classifyOrigin maps the issue's origin_type / origin_id columns into the
// analytics source labels. Unknown origin_type falls back to SourceManual
// with the warning logged — analytics drift is preferable to dropping the
// event entirely.
func classifyOrigin(issue db.Issue, opts IssueCreateOpts) (source, taskID, autopilotRunID string) {
	source = analytics.SourceManual
	if !issue.OriginType.Valid {
		return source, "", ""
	}
	originID := util.UUIDToString(issue.OriginID)
	switch issue.OriginType.String {
	case "quick_create":
		return analytics.SourceManual, originID, ""
	case "autopilot":
		return analytics.SourceAutopilot, "", originID
	default:
		slog.Warn("analytics: unknown issue origin type",
			"origin_type", issue.OriginType.String,
			"issue_id", util.UUIDToString(issue.ID),
		)
		return analytics.SourceManual, "", ""
	}
}

func (s *IssueService) maybeEnqueueOnAssign(ctx context.Context, issue db.Issue, initiator pgtype.UUID) {
	if !issue.AssigneeType.Valid || !issue.AssigneeID.Valid {
		return
	}
	if s.shouldEnqueueAgentTask(ctx, issue) {
		if _, err := s.TaskService.EnqueueTaskForIssueWithInitiator(ctx, issue, initiator); err != nil {
			slog.Warn("enqueue agent task on create failed",
				"issue_id", util.UUIDToString(issue.ID),
				"error", err)
		}
	}
	if s.shouldEnqueueSquadLeaderOnAssign(ctx, issue) {
		s.enqueueSquadLeaderTask(ctx, issue, initiator)
	}
}

// shouldEnqueueAgentTask returns true when an issue create or assignment
// should trigger the assigned agent. Inactive issues can be assigned silently.
func (s *IssueService) shouldEnqueueAgentTask(ctx context.Context, issue db.Issue) bool {
	if !issueAllowsAssignmentRun(issue.Status) {
		return false
	}
	return s.isAgentAssigneeReady(ctx, issue)
}

func (s *IssueService) isAgentAssigneeReady(ctx context.Context, issue db.Issue) bool {
	if !issue.AssigneeType.Valid || issue.AssigneeType.String != "agent" || !issue.AssigneeID.Valid {
		return false
	}
	agent, err := s.Queries.GetAgent(ctx, issue.AssigneeID)
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return false
	}
	return true
}

func (s *IssueService) shouldEnqueueSquadLeaderOnAssign(ctx context.Context, issue db.Issue) bool {
	if !issueAllowsAssignmentRun(issue.Status) {
		return false
	}
	return s.isSquadLeaderReady(ctx, issue)
}

func (s *IssueService) isSquadLeaderReady(ctx context.Context, issue db.Issue) bool {
	if !issue.AssigneeType.Valid || issue.AssigneeType.String != "squad" || !issue.AssigneeID.Valid {
		return false
	}
	squad, err := s.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
		ID:          issue.AssigneeID,
		WorkspaceID: issue.WorkspaceID,
	})
	if err != nil {
		return false
	}
	agent, err := s.Queries.GetAgent(ctx, squad.LeaderID)
	if err != nil {
		return false
	}
	ready, _, err := AgentReadiness(ctx, s.Queries, agent)
	if err != nil {
		return false
	}
	return ready
}

func (s *IssueService) enqueueSquadLeaderTask(ctx context.Context, issue db.Issue, initiator pgtype.UUID) {
	squad, err := s.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
		ID:          issue.AssigneeID,
		WorkspaceID: issue.WorkspaceID,
	})
	if err != nil {
		return
	}
	hasPending, err := s.Queries.HasPendingTaskForIssueAndAgent(ctx, db.HasPendingTaskForIssueAndAgentParams{
		IssueID: issue.ID,
		AgentID: squad.LeaderID,
	})
	if err != nil || hasPending {
		return
	}
	if _, err := s.TaskService.EnqueueTaskForSquadLeaderWithInitiator(ctx, issue, squad.LeaderID, initiator); err != nil {
		slog.Warn("enqueue squad leader task on create failed",
			"issue_id", util.UUIDToString(issue.ID),
			"squad_id", util.UUIDToString(squad.ID),
			"leader_id", util.UUIDToString(squad.LeaderID),
			"error", err)
	}
}
