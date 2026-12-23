package service

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// finishDBTX lets the complete/fail UPDATE succeed and returns no rows for
// every follow-up lookup.
type finishDBTX struct{ mockDBTX }

func (m *finishDBTX) QueryRow(_ context.Context, sql string, _ ...interface{}) pgx.Row {
	if strings.Contains(sql, "UPDATE agent_task_queue") {
		return &mockRow{task: &m.task}
	}
	return &mockRow{err: pgx.ErrNoRows}
}

// A follow-up task for the same (issue, agent) is only claimable once the
// current one ends, so finishing a task must wake the runtime instead of
// leaving the follow-up to the next poll.
func TestFinishedTaskWakesRuntime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(*TaskService) error
	}{
		{"complete", func(s *TaskService) error {
			_, err := s.CompleteTask(context.Background(), testUUID(1), nil, "", "")
			return err
		}},
		{"fail", func(s *TaskService) error {
			_, err := s.FailTask(context.Background(), testUUID(1), "", "", "", "agent_error")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wakeup := &stubWakeup{}
			mock := &finishDBTX{mockDBTX{task: db.AgentTaskQueue{
				ID:        testUUID(1),
				AgentID:   testUUID(2),
				RuntimeID: testUUID(3),
			}}}
			svc := &TaskService{Queries: db.New(mock), Bus: events.New(), Wakeup: wakeup}

			if err := tc.finish(svc); err != nil {
				t.Fatalf("finish: %v", err)
			}
			if len(wakeup.calls) != 1 || wakeup.calls[0].runtimeID != util.UUIDToString(testUUID(3)) {
				t.Fatalf("expected one wakeup for the task's runtime, got %+v", wakeup.calls)
			}
		})
	}
}
