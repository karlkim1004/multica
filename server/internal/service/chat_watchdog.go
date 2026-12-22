package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type ChatWatchdogRecovery struct {
	Status            string     `json:"status"`
	Reason            string     `json:"reason,omitempty"`
	MessageID         string     `json:"message_id,omitempty"`
	MessageAt         *time.Time `json:"message_at,omitempty"`
	OriginalTaskID    string     `json:"original_task_id"`
	TerminatedAt      *time.Time `json:"terminated_at"`
	ReplacementTaskID string     `json:"replacement_task_id,omitempty"`
	ReplacementAt     *time.Time `json:"replacement_at,omitempty"`
	AnswerID          string     `json:"answer_id,omitempty"`
	AnswerAt          *time.Time `json:"answer_at,omitempty"`
}

// RecoverWatchdogChat is the shared detection and recovery transaction. The
// original user row and task linkage are retained for auditing.
func RecoverWatchdogChat(ctx context.Context, starter TxStarter, sessionID, taskID, inputID pgtype.UUID, recover bool) (ChatWatchdogRecovery, error) {
	result := ChatWatchdogRecovery{OriginalTaskID: util.UUIDToString(taskID), Status: "ineligible"}
	tx, err := starter.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)

	var locked pgtype.UUID
	// Match the task-then-session lock order of completion and failure.
	if recover {
		err = tx.QueryRow(ctx, `SELECT id FROM agent_task_queue
			WHERE id = $1 AND chat_session_id = $2 FOR UPDATE`, taskID, sessionID).Scan(&locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return result, nil
		}
		if err != nil {
			return result, err
		}
	}
	parent, err := q.GetAgentTask(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if parent.ChatSessionID != sessionID || parent.IssueID.Valid || parent.AutopilotRunID.Valid ||
		parent.ParentTaskID.Valid || parent.ExecutionPolicy != "unrestricted" {
		return result, nil
	}
	if recover {
		err = tx.QueryRow(ctx, `SELECT id FROM chat_session
			WHERE id = $1 AND status = 'active' AND NOT is_external_relay FOR UPDATE`, sessionID).Scan(&locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return result, nil
		}
		if err != nil {
			return result, err
		}
	}

	var messageID pgtype.UUID
	var messageAt time.Time
	err = tx.QueryRow(ctx, `SELECT id, created_at FROM chat_message
		WHERE chat_session_id = $1 AND task_id = $2 AND role = 'user' AND id = $3`, sessionID, taskID, inputID).Scan(&messageID, &messageAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	messageAt = messageAt.UTC()
	result.MessageID, result.MessageAt = util.UUIDToString(messageID), &messageAt

	var replacementID pgtype.UUID
	var replacementAt time.Time
	var recordedAt time.Time
	err = tx.QueryRow(ctx, `SELECT id, created_at, (context->>'watchdog_confirmed_at')::timestamptz
		FROM agent_task_queue WHERE parent_task_id = $1
		AND context->>'watchdog_message_id' = $2 LIMIT 1`, taskID, result.MessageID).
		Scan(&replacementID, &replacementAt, &recordedAt)
	if err == nil {
		replacementAt = replacementAt.UTC()
		result.Status = "recovered"
		result.ReplacementTaskID, result.ReplacementAt = util.UUIDToString(replacementID), &replacementAt
		recordedAt = recordedAt.UTC()
		result.TerminatedAt = &recordedAt
		err := readWatchdogAnswer(ctx, tx, replacementID, sessionID, messageAt, &result)
		return result, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	if err := readWatchdogAnswer(ctx, tx, taskID, sessionID, messageAt, &result); err != nil {
		return result, err
	}
	if result.AnswerID != "" {
		result.Status = "already_answered"
		return result, nil
	}
	if !recover {
		if parent.Status == "running" {
			result.Status = "pending"
		}
		return result, nil
	}
	if parent.Status != "failed" || !parent.CompletedAt.Valid ||
		parent.Attempt >= parent.MaxAttempts || time.Since(messageAt) < 510*time.Second {
		return result, nil
	}
	// Native retry owns retryable failures while it has budget. This avoids
	// racing its enqueue without changing the existing retry path.
	if retryableReasons[parent.FailureReason.String] {
		return result, nil
	}
	terminatedAt := parent.CompletedAt.Time.UTC()
	result.TerminatedAt = &terminatedAt
	var eligible, followupPending bool
	err = tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM agent WHERE id = $3 AND runtime_id = $4 AND archived_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM chat_message WHERE chat_session_id = $1 AND role = 'user'
			AND (created_at, id) > ($5, $6))
		AND NOT EXISTS (SELECT 1 FROM agent_task_queue WHERE chat_session_id = $1
			AND (parent_task_id = $2 OR status IN ('queued','dispatched','running','waiting_local_directory'))),
        EXISTS (SELECT 1 FROM chat_message m
            JOIN agent_task_queue t ON t.id = m.task_id AND t.chat_session_id = m.chat_session_id
            WHERE m.chat_session_id = $1 AND m.role = 'user' AND (m.created_at, m.id) > ($5, $6)
            AND t.id <> $2 AND t.status IN ('queued','dispatched','running','waiting_local_directory','completed'))`,
		sessionID, taskID, parent.AgentID, parent.RuntimeID, messageAt, messageID).Scan(&eligible, &followupPending)
	if err != nil {
		return result, err
	}
	if !eligible {
		if followupPending {
			result.Reason = "followup_pending"
		}
		return result, nil
	}

	child, err := q.CreateRetryTask(ctx, taskID)
	if err != nil {
		return result, err
	}
	marker, err := json.Marshal(map[string]string{
		"watchdog_message_id": result.MessageID, "watchdog_confirmed_at": result.TerminatedAt.Format(time.RFC3339Nano),
	})
	if err != nil {
		return result, err
	}
	_, err = tx.Exec(ctx, `UPDATE agent_task_queue SET context = COALESCE(context, '{}'::jsonb) || $2::jsonb, force_fresh_session = true,
		session_id = NULL, work_dir = NULL, max_attempts = attempt WHERE id = $1`, child.ID, marker)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(ctx); err != nil {
		return result, err
	}
	replacementAt = child.CreatedAt.Time.UTC()
	result.Status = "recovered"
	result.ReplacementTaskID, result.ReplacementAt = util.UUIDToString(child.ID), &replacementAt
	return result, nil
}

func readWatchdogAnswer(ctx context.Context, tx pgx.Tx, taskID, sessionID pgtype.UUID, messageAt time.Time, result *ChatWatchdogRecovery) error {
	var answerID pgtype.UUID
	var answerAt time.Time
	err := tx.QueryRow(ctx, `SELECT m.id, m.created_at FROM chat_message m
		JOIN agent_task_queue t ON t.id = m.task_id
		WHERE t.id = $1 AND t.status = 'completed' AND m.chat_session_id = $2
		  AND m.role = 'assistant' AND m.failure_reason IS NULL AND m.autopilot_run_id IS NULL
		  AND m.created_at >= t.completed_at AND m.created_at >= $3 AND btrim(m.content) <> ''
		ORDER BY m.created_at, m.id LIMIT 1`, taskID, sessionID, messageAt).Scan(&answerID, &answerAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	answerAt = answerAt.UTC()
	result.AnswerID, result.AnswerAt = util.UUIDToString(answerID), &answerAt
	return nil
}
