package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func msg(role, content string) db.ChatMessage {
	return db.ChatMessage{Role: role, Content: content}
}

func contents(msgs []db.ChatMessage) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Content
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSplitChatMessages pins the message-selection logic behind the daemon
// chat prompt: the agent must receive every user message since its last reply
// (the MUL-2968 debounce can land several before one run fires), not just the
// most recent one.
func TestSplitChatMessages(t *testing.T) {
	report := msg("assistant", "scheduled report")
	report.AutopilotRunID = pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	intermediate := msg("assistant", "intermediate notice")
	failure := msg("assistant", "failed turn")
	failure.FailureReason = pgtype.Text{String: "agent_error", Valid: true}
	cases := []struct {
		name        string
		in          []db.ChatMessage
		want        []string
		wantHistory []string
	}{
		{
			name: "a scheduled report does not answer pending user messages",
			in: []db.ChatMessage{
				msg("user", "previous question"), msg("assistant", "previous reply"),
				msg("user", "queued question"), report, msg("user", "follow-up"), report,
			},
			want:        []string{"queued question", "follow-up"},
			wantHistory: []string{"previous question", "previous reply", "scheduled report", "scheduled report"},
		},
		{
			name: "a failed turn leaves both inputs pending for the queued task",
			in: []db.ChatMessage{
				msg("user", "previous question"), msg("assistant", "previous reply"),
				msg("user", "stalled question"), msg("user", "follow-up"), intermediate, failure,
			},
			want:        []string{"stalled question", "follow-up"},
			wantHistory: []string{"previous question", "previous reply", "intermediate notice", "failed turn"},
		},
		{
			name: "debounced burst with no prior reply delivers all",
			in:   []db.ChatMessage{msg("user", "看上海天气"), msg("user", "还有青岛")},
			want: []string{"看上海天气", "还有青岛"},
		},
		{
			name: "only messages after the last assistant reply",
			in: []db.ChatMessage{
				msg("user", "old q"), msg("assistant", "old a"),
				msg("user", "看上海天气"), msg("user", "还有青岛"),
			},
			want: []string{"看上海天气", "还有青岛"},
		},
		{
			name: "single new message after a reply",
			in: []db.ChatMessage{
				msg("user", "看上海天气"), msg("user", "还有青岛"),
				msg("assistant", "weather…"), msg("user", "深圳呢"),
			},
			want: []string{"深圳呢"},
		},
		{
			name: "no trailing user message (last is assistant)",
			in:   []db.ChatMessage{msg("user", "hi"), msg("assistant", "done")},
			want: []string{},
		},
		{
			name: "empty history",
			in:   []db.ChatMessage{},
			want: []string{},
		},
		{
			name: "single user message",
			in:   []db.ChatMessage{msg("user", "hi")},
			want: []string{"hi"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history, unanswered := splitChatMessages(tc.in, pgtype.Timestamptz{}, nil, func(message db.ChatMessage) (pgtype.Timestamptz, bool) {
				return pgtype.Timestamptz{}, message.Content != intermediate.Content
			})
			got := contents(unanswered)
			if !eq(got, tc.want) {
				t.Fatalf("unanswered messages = %v, want %v", got, tc.want)
			}
			if tc.wantHistory != nil && !eq(contents(history), tc.wantHistory) {
				t.Fatalf("history = %v, want %v", contents(history), tc.wantHistory)
			}
		})
	}
}

func TestSplitChatMessages_FollowUpDuringReply(t *testing.T) {
	stamp := func(seconds int64) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: time.Unix(seconds, 0), Valid: true}
	}
	first := msg("user", "initial question")
	first.CreatedAt = stamp(1)
	followUp := msg("user", "follow-up during reply")
	followUp.CreatedAt = stamp(3)
	reply := msg("assistant", "answer to initial question")
	reply.CreatedAt = stamp(4)
	next := msg("user", "saved after next dispatch")
	next.CreatedAt = stamp(6)
	history, unanswered := splitChatMessages([]db.ChatMessage{first, followUp, reply, next},
		stamp(5), nil, func(db.ChatMessage) (pgtype.Timestamptz, bool) { return stamp(2), true })
	if !eq(contents(unanswered), []string{followUp.Content}) {
		t.Fatalf("unanswered messages = %v, want follow-up", contents(unanswered))
	}
	if !eq(contents(history), []string{first.Content, reply.Content}) {
		t.Fatalf("history = %v, want initial question and reply", contents(history))
	}
}

// TestBuildChatHistoryText pins the NEX-964 fix: when a chat task has no
// native session to resume (runtime switch, cold start after a failed
// turn, etc.), the daemon reconstructs the prior conversation from
// chat_message rows so the agent doesn't start from zero. This function
// renders those rows into the "Role: content" transcript injected into the
// prompt.
func TestBuildChatHistoryText(t *testing.T) {
	t.Run("empty history yields empty text", func(t *testing.T) {
		if got := buildChatHistoryText(nil); got != "" {
			t.Fatalf("buildChatHistoryText(nil) = %q, want empty", got)
		}
	})

	t.Run("renders roles and preserves order", func(t *testing.T) {
		in := []db.ChatMessage{msg("user", "my favorite color is blue"), msg("assistant", "got it, blue.")}
		got := buildChatHistoryText(in)
		want := "User: my favorite color is blue\nAssistant: got it, blue."
		if got != want {
			t.Fatalf("buildChatHistoryText = %q, want %q", got, want)
		}
	})

	t.Run("skips blank messages", func(t *testing.T) {
		in := []db.ChatMessage{msg("user", "  "), msg("user", "hi"), msg("assistant", "")}
		got := buildChatHistoryText(in)
		if got != "User: hi" {
			t.Fatalf("buildChatHistoryText = %q, want %q", got, "User: hi")
		}
	})

	t.Run("truncates to the char budget, keeping the most recent messages and marking the cut", func(t *testing.T) {
		in := make([]db.ChatMessage, 0, 2000)
		for i := 0; i < 2000; i++ {
			in = append(in, msg("user", "x"))
		}
		in = append(in, msg("assistant", "the most recent reply"))
		got := buildChatHistoryText(in)
		if len(got) > chatHistoryCharBudget+len("[earlier messages omitted for length]\n") {
			t.Fatalf("buildChatHistoryText result too long: %d chars", len(got))
		}
		if !strings.HasPrefix(got, "[earlier messages omitted for length]\n") {
			t.Fatalf("expected truncation marker, got prefix %q", got[:min(60, len(got))])
		}
		if !strings.HasSuffix(got, "Assistant: the most recent reply") {
			t.Fatalf("expected the most recent message to survive truncation, got suffix %q", got[max(0, len(got)-60):])
		}
	})
}

func TestClaimTask_ChatCoalescedFollowUpsDoNotRunEmpty(t *testing.T) {
	testChatCoalescedFollowUps(t, 0)
}

func TestClaimTask_ChatCoalescedFollowUpsRetireAnsweredRetry(t *testing.T) {
	testChatCoalescedFollowUps(t, 1)
}

func TestClaimTask_ChatCoalescedFollowUpsRetireSecondGenerationRetry(t *testing.T) {
	testChatCoalescedFollowUps(t, 2)
}

func testChatCoalescedFollowUps(t *testing.T, retryDepth int) {
	t.Helper()
	ctx := context.Background()
	agent, runtime, daemon := createRuntimeGuardAgent(t, ctx)
	session := createHandlerTestChatSession(t, agent)
	send := func(content string) SendChatMessageResponse {
		t.Helper()
		req := newRequest("POST", "/api/chat-sessions/"+session+"/messages", map[string]any{"content": content})
		req = withChatTestWorkspaceCtx(t, withURLParam(req, "sessionId", session))
		w := httptest.NewRecorder()
		testHandler.SendChatMessage(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("send %q = %d: %s", content, w.Code, w.Body.String())
		}
		var result SendChatMessageResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	start := func(id string) pgtype.UUID {
		t.Helper()
		key := parseUUID(id)
		if _, err := testHandler.TaskService.StartTask(ctx, key); err != nil {
			t.Fatal(err)
		}
		return key
	}
	finish := func(id pgtype.UUID) {
		t.Helper()
		if _, err := testHandler.TaskService.CompleteTask(ctx, id, []byte(`{"output":"answer"}`), "", ""); err != nil {
			t.Fatal(err)
		}
	}

	first := send("A")
	if got := claimTaskForRuntimeGuard(t, runtime, daemon).ChatMessage; got != "A" {
		t.Fatalf("first claim = %q, want A", got)
	}
	active := start(first.TaskID)
	if retryDepth == 2 {
		if _, err := testPool.Exec(ctx, "UPDATE agent_task_queue SET max_attempts = 3 WHERE id = $1", active); err != nil {
			t.Fatal(err)
		}
		if _, err := testHandler.TaskService.FailTask(ctx, active, "test timeout", "", "", "timeout"); err != nil {
			t.Fatal(err)
		}
		var retryID string
		if err := testPool.QueryRow(ctx, "SELECT id FROM agent_task_queue WHERE parent_task_id = $1", active).Scan(&retryID); err != nil {
			t.Fatal(err)
		}
		if got := claimTaskForRuntimeGuard(t, runtime, daemon).ChatMessage; got != "A" {
			t.Fatalf("unanswered retry input = %q, want A", got)
		}
		active = start(retryID)
	}
	second := send("B")
	third := send("C")
	want := "B\n\nC"
	if retryDepth > 0 {
		if _, err := testHandler.TaskService.FailTask(ctx, active, "test timeout", "", "", "timeout"); err != nil {
			t.Fatal(err)
		}
		want = "A\n\n" + want
	} else {
		finish(active)
	}
	if got := claimTaskForRuntimeGuard(t, runtime, daemon).ChatMessage; got != want {
		t.Fatalf("second claim = %q, want %q", got, want)
	}
	finish(start(second.TaskID))
	if got := claimRuntimeGuardTaskOrNil(t, runtime, daemon); got != nil {
		t.Fatalf("third claim dispatched a redundant task with input %q", got.ChatMessage)
	}
	task, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(third.TaskID))
	if err != nil || task.Status != "completed" || task.StartedAt.Valid {
		t.Fatalf("redundant task status=%q started=%t err=%v", task.Status, task.StartedAt.Valid, err)
	}
	var kept string
	if err := testPool.QueryRow(ctx, "SELECT content FROM chat_message WHERE id = $1 AND task_id = $2", third.MessageID, third.TaskID).Scan(&kept); err != nil || kept != "C" {
		t.Fatalf("stored C = %q, err=%v", kept, err)
	}
	if retryDepth > 0 {
		if got := claimRuntimeGuardTaskOrNil(t, runtime, daemon); got != nil {
			t.Fatalf("answered retry was dispatched with input %q", got.ChatMessage)
		}
		var status string
		var startedAt pgtype.Timestamptz
		err := testPool.QueryRow(ctx, `
			SELECT status, started_at FROM agent_task_queue WHERE parent_task_id = $1
		`, active).Scan(&status, &startedAt)
		if err != nil || status != "completed" || startedAt.Valid {
			t.Fatalf("answered retry status=%q started=%t err=%v", status, startedAt.Valid, err)
		}
	}

	send("D")
	if got := claimTaskForRuntimeGuard(t, runtime, daemon).ChatMessage; got != "D" {
		t.Fatalf("next claim = %q, want D", got)
	}
}

func TestClaimTask_ChatWatchdogReplyConsumesOnlyTarget(t *testing.T) {
	ctx := context.Background()
	agent, runtime, daemon := createRuntimeGuardAgent(t, ctx)
	session := createHandlerTestChatSession(t, agent)
	var parent, target, watchdog string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status)
		VALUES ($1,$2,$3,'failed') RETURNING id
	`, agent, runtime, session).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO chat_message (chat_session_id,role,content,task_id)
		VALUES ($1,'user','WATCHDOG-TARGET',$2) RETURNING id
	`, session, parent).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, "INSERT INTO chat_message (chat_session_id,role,content) VALUES ($1,'user','PENDING')", session); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id,runtime_id,chat_session_id,status,parent_task_id,force_fresh_session,context)
		VALUES ($1,$2,$3,'queued',$4,true,jsonb_build_object('watchdog_message_id',$5::text)) RETURNING id
	`, agent, runtime, session, parent, target).Scan(&watchdog); err != nil {
		t.Fatal(err)
	}
	if got := claimTaskForRuntimeGuard(t, runtime, daemon).ChatMessage; got != "WATCHDOG-TARGET" {
		t.Fatalf("watchdog claim = %q", got)
	}
	id := parseUUID(watchdog)
	if _, err := testHandler.TaskService.StartTask(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.TaskService.CompleteTask(ctx, id, []byte(`{"output":"watchdog answer"}`), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, "INSERT INTO chat_message (chat_session_id,role,content) VALUES ($1,'user','NEXT')", session); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO agent_task_queue (agent_id,runtime_id,chat_session_id,status)
		VALUES ($1,$2,$3,'queued')
	`, agent, runtime, session); err != nil {
		t.Fatal(err)
	}
	if got := claimTaskForRuntimeGuard(t, runtime, daemon).ChatMessage; got != "PENDING\n\nNEXT" {
		t.Fatalf("claim after watchdog = %q, want only PENDING and NEXT", got)
	}
}
