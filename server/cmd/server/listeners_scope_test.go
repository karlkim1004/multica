package main

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestRegisterListeners_PrivateReportOnlyReachesRecipient(t *testing.T) {
	bus := events.New()
	fb := &fakeBroadcaster{}
	registerListeners(bus, fb, fakeAudience{})
	const report = "private financial report: account balance 12345"
	bus.Publish(events.Event{
		Type: protocol.EventChatMessage, WorkspaceID: "shared-workspace",
		ActorType: "agent", ActorID: "report-agent", ChatSessionID: "private-chat",
		RecipientUserID: "report-owner",
		Payload:         protocol.ChatMessagePayload{ChatSessionID: "private-chat", MessageID: "report-message", Role: "assistant", Content: report},
	})
	if len(fb.workspaceCalls) != 0 || len(fb.scopeCalls) != 0 || fb.broadcastCalled != 0 {
		t.Fatalf("private report escaped recipient routing: workspace=%d scope=%d global=%d", len(fb.workspaceCalls), len(fb.scopeCalls), fb.broadcastCalled)
	}
	if len(fb.userCalls) != 1 || fb.userCalls[0].userID != "report-owner" {
		t.Fatalf("report must reach only its owner: %+v", fb.userCalls)
	}
	if len(fb.userCalls[0].exclude) != 0 {
		t.Fatal("owner's active workspace connection must receive the report")
	}
	var received struct {
		Type    string                      `json:"type"`
		Payload protocol.ChatMessagePayload `json:"payload"`
	}
	if err := json.Unmarshal(fb.userCalls[0].msg, &received); err != nil {
		t.Fatal(err)
	}
	if received.Type != protocol.EventChatMessage || received.Payload.Content != report || received.Payload.ChatSessionID != "private-chat" {
		t.Fatalf("owner did not receive the complete report: %+v", received)
	}
}

// fakeBroadcaster records every fanout call so tests can assert which scope a
// given event landed on.
type fakeBroadcaster struct {
	mu              sync.Mutex
	scopeCalls      []scopeCall
	workspaceCalls  []workspaceCall
	userCalls       []userCall
	broadcastCalled int
}

type scopeCall struct {
	scopeType, scopeID string
	msg                []byte
}
type workspaceCall struct {
	workspaceID string
	msg         []byte
}
type userCall struct {
	userID  string
	msg     []byte
	exclude []string
}

func (f *fakeBroadcaster) BroadcastToScope(scopeType, scopeID string, message []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopeCalls = append(f.scopeCalls, scopeCall{scopeType, scopeID, message})
}
func (f *fakeBroadcaster) BroadcastToWorkspace(workspaceID string, message []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workspaceCalls = append(f.workspaceCalls, workspaceCall{workspaceID, message})
}
func (f *fakeBroadcaster) SendToUser(userID string, message []byte, excludeWorkspace ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userCalls = append(f.userCalls, userCall{userID, message, excludeWorkspace})
}
func (f *fakeBroadcaster) Broadcast(message []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcastCalled++
}

// fakeAudience answers reader lookups from maps; anything absent is an error.
type fakeAudience struct {
	tasks map[string]db.ListTaskAudiencesRow
	chats map[string]string
}

func (f fakeAudience) ListTaskAudiences(_ context.Context, ids []pgtype.UUID) ([]db.ListTaskAudiencesRow, error) {
	row, ok := f.tasks[util.UUIDToString(ids[0])]
	if !ok {
		return nil, errors.New("lookup failed")
	}
	return []db.ListTaskAudiencesRow{row}, nil
}

func (f fakeAudience) GetChatSessionReader(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) {
	reader, ok := f.chats[util.UUIDToString(id)]
	if !ok {
		return pgtype.UUID{}, pgx.ErrNoRows
	}
	return util.MustParseUUID(reader), nil
}

// TestRegisterListeners_TaskAndChatRouting pins who receives task and chat
// events. Issue tasks must stay on workspace fanout (PR #1429: clients do not
// subscribe per task), chat content must reach its reader only, and anything
// unresolved must reach nobody.
func TestRegisterListeners_TaskAndChatRouting(t *testing.T) {
	const (
		reader     = "00000000-0000-4000-8000-000000000001"
		issueTask  = "00000000-0000-4000-8000-000000000002"
		chatTask   = "00000000-0000-4000-8000-000000000003"
		orphanTask = "00000000-0000-4000-8000-000000000004"
		unknown    = "00000000-0000-4000-8000-000000000005"
		chat       = "00000000-0000-4000-8000-000000000006"
	)
	audience := fakeAudience{
		tasks: map[string]db.ListTaskAudiencesRow{
			issueTask:  {},
			chatTask:   {Restricted: true, ReaderID: util.MustParseUUID(reader)},
			orphanTask: {Restricted: true},
		},
		chats: map[string]string{chat: reader},
	}
	cases := []struct {
		name          string
		event         events.Event
		wantWorkspace string // event type seen by the room
		wantUser      string
	}{
		{"issue message", events.Event{Type: protocol.EventTaskMessage, TaskID: issueTask}, protocol.EventTaskMessage, ""},
		{"issue lifecycle", events.Event{Type: protocol.EventTaskQueued, TaskID: issueTask}, protocol.EventTaskQueued, ""},
		{"chat task message", events.Event{Type: protocol.EventTaskMessage, TaskID: chatTask}, "", reader},
		{"chat task progress", events.Event{Type: protocol.EventTaskProgress, TaskID: chatTask}, "", reader},
		{"chat task lifecycle", events.Event{Type: protocol.EventTaskCompleted, TaskID: chatTask}, protocol.EventTaskActivity, reader},
		{"orphan task lifecycle", events.Event{Type: protocol.EventTaskCancelled, TaskID: orphanTask}, protocol.EventTaskActivity, ""},
		{"task lookup error", events.Event{Type: protocol.EventTaskMessage, TaskID: unknown}, "", ""},
		{"task id missing", events.Event{Type: protocol.EventTaskMessage}, "", ""},
		{"chat done", events.Event{Type: protocol.EventChatDone, ChatSessionID: chat}, "", reader},
		{"chat unknown", events.Event{Type: protocol.EventChatDone, ChatSessionID: unknown}, "", ""},
		{"chat id missing", events.Event{Type: protocol.EventChatMessage}, "", ""},
		{"deleted chat keeps recipient", events.Event{Type: protocol.EventChatSessionDeleted, ChatSessionID: unknown, RecipientUserID: reader}, "", reader},
		{"unclassified type", events.Event{Type: "future:event"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := events.New()
			fb := &fakeBroadcaster{}
			registerListeners(bus, fb, audience)
			tc.event.WorkspaceID = "ws-1"
			tc.event.Payload = map[string]any{"content": "SENTINEL"}
			bus.Publish(tc.event)

			if len(fb.scopeCalls) != 0 || fb.broadcastCalled != 0 {
				t.Fatalf("unexpected scope or global fanout: %+v", fb)
			}
			gotUser := ""
			for _, c := range fb.userCalls {
				gotUser += c.userID
			}
			if gotUser != tc.wantUser {
				t.Fatalf("user delivery = %q, want %q", gotUser, tc.wantUser)
			}
			gotWorkspace := ""
			for _, c := range fb.workspaceCalls {
				var frame struct{ Type string }
				if err := json.Unmarshal(c.msg, &frame); err != nil {
					t.Fatal(err)
				}
				gotWorkspace += frame.Type
				if frame.Type == protocol.EventTaskActivity && strings.Contains(string(c.msg), "SENTINEL") {
					t.Fatalf("activity frame carries content: %s", c.msg)
				}
			}
			if gotWorkspace != tc.wantWorkspace {
				t.Fatalf("workspace delivery = %q, want %q", gotWorkspace, tc.wantWorkspace)
			}
		})
	}
}

// TestEveryEventTypeHasAnAudience fails when an event type is added to
// pkg/protocol without deciding who may receive it.
func TestEveryEventTypeHasAnAudience(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "../../pkg/protocol/events.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "Event") {
				continue
			}
			value, err := strconv.Unquote(spec.Values[i].(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			declared[value] = true
			audience, known := eventAudiences[value]
			if !known {
				t.Errorf("%s (%q) has no entry in eventAudiences", name.Name, value)
			}
			// The two families that carry chat content must never be widened.
			if strings.HasPrefix(value, "chat:") && audience != audienceChat {
				t.Errorf("%q must use audienceChat", value)
			}
			if strings.HasPrefix(value, "task:") && value != protocol.EventTaskActivity && audience != audienceTask {
				t.Errorf("%q must use audienceTask", value)
			}
		}
		return true
	})
	if len(declared) < 70 {
		t.Fatalf("parsed only %d event types", len(declared))
	}
	for value := range eventAudiences {
		if !declared[value] {
			t.Errorf("eventAudiences has %q, which pkg/protocol does not declare", value)
		}
	}
}
