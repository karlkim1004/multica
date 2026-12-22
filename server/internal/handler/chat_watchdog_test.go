package handler

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

func TestChatWatchdogPreservesNativeRetries(t *testing.T) {
	ctx := context.Background()
	fixture := newSquadCommentTriggerFixture(t)
	var session string
	err := testPool.QueryRow(ctx, `
		INSERT INTO chat_session (workspace_id, agent_id, creator_id, title)
		VALUES ($1,$2,$3,'Retry regression') RETURNING id
	`, testWorkspaceID, fixture.LeaderID, testUserID).Scan(&session)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := testPool.Exec(ctx, "DELETE FROM chat_session WHERE id = $1", session); err != nil {
			t.Error(err)
		}
	})

	for _, kind := range []string{"chat", "issue"} {
		t.Run(kind, func(t *testing.T) {
			var issueID, sessionID any
			if kind == "chat" {
				sessionID = session
			} else {
				issueID = fixture.Issue.ID
			}
			var parent string
			err := testPool.QueryRow(ctx, `
				INSERT INTO agent_task_queue (agent_id,runtime_id,issue_id,chat_session_id,
					status,attempt,max_attempts,failure_reason,completed_at)
				VALUES ($1,$2,$3,$4,'failed',1,3,'timeout',now()) RETURNING id
			`, fixture.LeaderID, testRuntimeID, issueID, sessionID).Scan(&parent)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := testPool.Exec(ctx,
					"DELETE FROM agent_task_queue WHERE id = $1 OR parent_task_id = $1", parent); err != nil {
					t.Error(err)
				}
			})
			input := parent // Cross-kind request also exercises session binding.
			if kind == "chat" {
				err = testPool.QueryRow(ctx, `
					INSERT INTO chat_message (chat_session_id,role,content,task_id,created_at)
					VALUES ($1,'user','Retry regression',$2,now()-interval '10 minutes') RETURNING id
				`, session, parent).Scan(&input)
				if err != nil {
					t.Fatal(err)
				}
			}
			taskID := util.MustParseUUID(parent)
			outcome, err := service.RecoverWatchdogChat(ctx, testPool, util.MustParseUUID(session),
				taskID, util.MustParseUUID(input), true)
			if err != nil || outcome.Status != "ineligible" || outcome.ReplacementTaskID != "" {
				t.Fatalf("watchdog must leave native retry eligible: %+v, %v", outcome, err)
			}
			if kind == "chat" {
				// Cancellation by the session owner must not be undone by a delayed
				// watchdog request for an input that is already past its threshold.
				if _, err := testPool.Exec(ctx, `UPDATE agent_task_queue
					SET status = 'cancelled', failure_reason = NULL WHERE id = $1`, parent); err != nil {
					t.Fatal(err)
				}
				cancelled, err := service.RecoverWatchdogChat(ctx, testPool, util.MustParseUUID(session),
					taskID, util.MustParseUUID(input), true)
				if err != nil || cancelled.Status != "ineligible" || cancelled.ReplacementTaskID != "" {
					t.Fatalf("watchdog must respect cancellation: %+v, %v", cancelled, err)
				}
				if _, err := testPool.Exec(ctx, `UPDATE agent_task_queue
					SET status = 'failed', failure_reason = 'timeout' WHERE id = $1`, parent); err != nil {
					t.Fatal(err)
				}
			}
			task, err := testHandler.Queries.GetAgentTask(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			child, err := testHandler.TaskService.MaybeRetryFailedTask(ctx, task)
			if err != nil || child == nil {
				t.Fatalf("native retry returned %+v, %v", child, err)
			}
			if child.ParentTaskID != taskID || child.ChatSessionID != task.ChatSessionID ||
				child.IssueID != task.IssueID || child.Attempt != 2 || child.Status != "queued" {
				t.Fatalf("native retry changed lineage: %+v", child)
			}
		})
	}
}
