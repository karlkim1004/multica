package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type audienceNode struct {
	url string
	bus *events.Bus
	hub *realtime.Hub
}

func newAudienceNode(t *testing.T, wrap func(*realtime.Hub) realtime.Broadcaster) audienceNode {
	t.Helper()
	hub := realtime.NewHub()
	go hub.Run()
	hub.SetAuthorizer(newScopeAuthorizer(db.New(testPool)))
	bus := events.New()
	registerListeners(bus, wrap(hub), db.New(testPool))
	srv := httptest.NewServer(NewRouter(testPool, hub, bus, analytics.NoopClient{}, nil))
	t.Cleanup(srv.Close)
	return audienceNode{url: srv.URL, bus: bus, hub: hub}
}

func audienceCall(t *testing.T, base, token, method, path string, body any) string {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(method, base+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, out)
	}
	return string(out)
}

type audienceClient struct {
	name   string
	userID string
	room   bool // receives workspace events
	conn   *websocket.Conn
}

func dialAudience(t *testing.T, node audienceNode, name, userID, token string, room bool, scopes ...[2]string) *audienceClient {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(node.url, "http")+"/ws?workspace_id="+testWorkspaceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(map[string]any{"type": "auth", "payload": map[string]string{"token": token}}); err != nil {
		t.Fatal(err)
	}
	// Explicit subscriptions double as a readiness check: the hub answers only
	// once the connection is registered.
	for _, s := range scopes {
		if err := conn.WriteJSON(map[string]any{"type": "subscribe", "payload": map[string]string{"scope": s[0], "id": s[1]}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.WriteJSON(map[string]string{"type": "ping"}); err != nil {
		t.Fatal(err)
	}
	c := &audienceClient{name: name, userID: userID, room: room, conn: conn}
	c.readUntil(t, `"pong"`)
	return c
}

// readUntil returns every frame up to the point where all markers were seen.
// A timeout is a test failure, never evidence that nothing was delivered.
func (c *audienceClient) readUntil(t *testing.T, markers ...string) []string {
	t.Helper()
	var frames []string
	pending := map[string]bool{}
	for _, m := range markers {
		pending[m] = true
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	for len(pending) > 0 {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			t.Fatalf("%s: connection failed before the end marker: %v", c.name, err)
		}
		frames = append(frames, string(raw))
		for m := range pending {
			if strings.Contains(string(raw), m) {
				delete(pending, m)
			}
		}
	}
	return frames
}

func countFrames(frames []string, eventType, content string) int {
	n := 0
	for _, f := range frames {
		if strings.Contains(f, `"type":"`+eventType+`"`) && strings.Contains(f, content) {
			n++
		}
	}
	return n
}

func runChatAudience(t *testing.T, api, sockets audienceNode) {
	ctx := context.Background()
	f := newDaemonGateFixture(t)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`UPDATE agent SET visibility='workspace', max_concurrent_tasks=5 WHERE id=$1`, f.agentID)
	mustExec(`DELETE FROM agent_task_queue WHERE agent_id=$1`, f.agentID)

	// The chat is opened by an admin so that the workspace owner, who can see
	// everything else, is among the people who must not receive it.
	readerID, reader := gateUser(t, "admin")
	otherAdminID, otherAdmin := gateUser(t, "admin")
	memberID, member := gateUser(t, "member")
	writerID, writer := gateUser(t, "general_user")

	question, input, output, answer, failure := "Q-"+uuid.NewString(), "I-"+uuid.NewString(), "O-"+uuid.NewString(), "A-"+uuid.NewString(), "E-"+uuid.NewString()
	secrets := []string{question, input, output, answer, failure}

	var session struct{ ID string }
	if err := json.Unmarshal([]byte(audienceCall(t, api.url, reader, "POST", "/api/chat/sessions", map[string]string{"agent_id": f.agentID, "title": "t"})), &session); err != nil {
		t.Fatal(err)
	}

	readers := []*audienceClient{
		dialAudience(t, sockets, "reader tab 1", readerID, reader, true),
		dialAudience(t, sockets, "reader tab 2", readerID, reader, true),
	}
	chatScope := [2]string{"chat", session.ID}
	others := []*audienceClient{
		dialAudience(t, sockets, "owner", testUserID, testToken, true, chatScope),
		dialAudience(t, sockets, "admin", otherAdminID, otherAdmin, true, chatScope),
		dialAudience(t, sockets, "member", memberID, member, true, chatScope),
		dialAudience(t, sockets, "general_user", writerID, writer, false, chatScope),
	}

	send := func() string {
		var sent struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal([]byte(audienceCall(t, api.url, reader, "POST", "/api/chat/sessions/"+session.ID+"/messages", map[string]string{"content": question})), &sent); err != nil {
			t.Fatal(err)
		}
		return sent.TaskID
	}
	run := func(taskID string) {
		audienceCall(t, api.url, testToken, "POST", "/api/daemon/runtimes/"+f.runtimeID+"/tasks/claim", map[string]any{})
		audienceCall(t, api.url, testToken, "POST", "/api/daemon/tasks/"+taskID+"/start", map[string]any{})
		audienceCall(t, api.url, testToken, "POST", "/api/daemon/tasks/"+taskID+"/messages", map[string]any{"messages": []map[string]any{
			{"seq": 1, "type": "tool_use", "tool": "Bash", "input": map[string]string{"command": input}},
			{"seq": 2, "type": "tool_result", "tool": "Bash", "output": output},
		}})
		audienceCall(t, api.url, testToken, "POST", "/api/daemon/tasks/"+taskID+"/progress", map[string]any{"summary": output, "step": 1, "total": 2})
	}
	done := send()
	run(done)
	audienceCall(t, api.url, testToken, "POST", "/api/daemon/tasks/"+done+"/complete", map[string]any{"output": answer})
	failed := send()
	run(failed)
	audienceCall(t, api.url, testToken, "POST", "/api/daemon/tasks/"+failed+"/fail", map[string]any{"error": failure, "failure_reason": "agent_error"})

	// An issue task must still stream to the whole workspace.
	issueText := "ISSUE-" + uuid.NewString()
	issueTask := gateScan(t, `INSERT INTO agent_task_queue (agent_id, issue_id, runtime_id, status) VALUES ($1, $2, $3, 'running') RETURNING id`, f.agentID, f.issueID, f.runtimeID)
	audienceCall(t, api.url, testToken, "POST", "/api/daemon/tasks/"+issueTask+"/messages", map[string]any{"messages": []map[string]any{{"seq": 1, "type": "text", "content": issueText}}})

	// End markers, one per delivery path, because the relay orders frames only
	// within a scope.
	roomEnd, userEnd := "ROOM-END-"+uuid.NewString(), "USER-END-"+uuid.NewString()
	api.bus.Publish(events.Event{Type: protocol.EventIssueCreated, WorkspaceID: testWorkspaceID, ActorType: "system", Payload: map[string]any{"m": roomEnd}})
	all := append(append([]*audienceClient{}, readers...), others...)
	seenUser := map[string]bool{}
	for _, c := range all {
		if !seenUser[c.userID] {
			seenUser[c.userID] = true
			api.bus.Publish(events.Event{Type: protocol.EventInboxNew, WorkspaceID: testWorkspaceID, ActorType: "system", Payload: map[string]any{"item": map[string]any{"recipient_id": c.userID, "m": userEnd}}})
		}
	}
	collect := func(c *audienceClient) []string {
		if c.room {
			return c.readUntil(t, roomEnd, userEnd)
		}
		return c.readUntil(t, userEnd)
	}

	// The reader first: absence elsewhere means nothing unless this arrived.
	for _, c := range readers {
		frames := collect(c)
		for _, want := range []struct {
			event, content string
			count          int
		}{
			{"chat:message", question, 2},
			{"task:message", input, 2},
			{"task:message", output, 2},
			{"task:progress", output, 2},
			{"chat:done", answer, 1},
			{"task:queued", done, 1},
			{"task:dispatch", done, 1},
			{"task:completed", done, 1},
			{"task:failed", failed, 1},
			{"task:message", issueText, 1},
		} {
			if got := countFrames(frames, want.event, want.content); got != want.count {
				t.Errorf("%s: %s delivered %d times, want %d", c.name, want.event, got, want.count)
			}
		}
	}
	for _, c := range others {
		frames := collect(c)
		for _, frame := range frames {
			for _, s := range append([]string{done, failed}, secrets...) {
				if strings.Contains(frame, s) {
					t.Errorf("%s received chat data: %.120s", c.name, frame)
				}
			}
			if strings.Contains(frame, session.ID) && !strings.Contains(frame, `"subscribe_error"`) {
				t.Errorf("%s received the chat session id: %.120s", c.name, frame)
			}
		}
		if c.room {
			if countFrames(frames, "task:activity", "") == 0 {
				t.Errorf("%s got no presence signal", c.name)
			}
			if got := countFrames(frames, "task:message", issueText); got != 1 {
				t.Errorf("%s: issue transcript delivered %d times, want 1", c.name, got)
			}
		}
	}

	// Lists: status stays, content goes.
	type listed struct {
		ID     string
		Status string
		Kind   string
	}
	for _, path := range []string{"/api/agents/" + f.agentID + "/tasks", "/api/agent-task-snapshot"} {
		if body := audienceCall(t, api.url, reader, "GET", path, nil); !strings.Contains(body, answer) && !strings.Contains(body, failure) {
			t.Errorf("reader lost task content on %s", path)
		}
		for name, token := range map[string]string{"owner": testToken, "admin": otherAdmin, "member": member} {
			body := audienceCall(t, api.url, token, "GET", path, nil)
			for _, s := range secrets {
				if strings.Contains(body, s) {
					t.Errorf("%s reads chat content from %s", name, path)
				}
			}
			var tasks []listed
			if err := json.Unmarshal([]byte(body), &tasks); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, task := range tasks {
				found = found || (task.ID == failed && task.Status == "failed" && task.Kind == "chat")
			}
			if !found {
				t.Errorf("%s lost the task status on %s", name, path)
			}
		}
	}
	scheduling := map[string]any{"task_ids": []string{done, failed}}
	if body := audienceCall(t, api.url, reader, "POST", "/api/scheduling-tasks", scheduling); !strings.Contains(body, answer) || !strings.Contains(body, failure) {
		t.Error("reader lost scheduling task content")
	}
	if body := audienceCall(t, api.url, member, "POST", "/api/scheduling-tasks", scheduling); strings.Contains(body, answer) || strings.Contains(body, failure) || !strings.Contains(body, done) {
		t.Errorf("member scheduling view is wrong: %.200s", body)
	}

	// Daemon routes accept owners and admins, who are not the chat's reader.
	if code, body := gateCall(t, testToken, "GET", "/api/daemon/tasks/"+done+"/messages", nil, nil); code != http.StatusForbidden || strings.Contains(body, output) {
		t.Errorf("owner daemon transcript status = %d, want 403", code)
	}
	for _, path := range []string{"/complete", "/fail"} {
		if _, body := gateCall(t, otherAdmin, "POST", "/api/daemon/tasks/"+done+path, map[string]any{"output": "x", "error": "x"}, nil); strings.Contains(body, answer) {
			t.Errorf("admin reads the answer from the %s response", path)
		}
	}

	// Deleting the chat clears the task's link to it. The leftover row must not
	// turn into an ordinary task that anyone can read.
	audienceCall(t, api.url, reader, "DELETE", "/api/chat/sessions/"+session.ID, nil)
	for name, token := range map[string]string{"owner": testToken, "member": member} {
		body := audienceCall(t, api.url, token, "GET", "/api/agents/"+f.agentID+"/tasks", nil)
		if strings.Contains(body, answer) || strings.Contains(body, failure) || !strings.Contains(body, done) {
			t.Errorf("%s view after chat deletion is wrong", name)
		}
	}
	// Cancelling a finished task returns the stored row.
	for name, token := range map[string]string{"owner": testToken, "admin": otherAdmin, "member": member} {
		for _, id := range []string{done, failed} {
			body := audienceCall(t, api.url, token, "POST", "/api/tasks/"+id+"/cancel", nil)
			if strings.Contains(body, answer) || strings.Contains(body, failure) || !strings.Contains(body, id) {
				t.Errorf("%s cancel response after chat deletion is wrong: %.200s", name, body)
			}
		}
	}
}

func TestChatContentReachesOnlyItsReader(t *testing.T) {
	node := newAudienceNode(t, func(h *realtime.Hub) realtime.Broadcaster { return h })
	runChatAudience(t, node, node)
}

// TestChatContentReachesOnlyItsReaderAcrossNodes publishes on one node while
// every browser is connected to another, so all frames travel through Redis.
func TestChatContentReachesOnlyItsReaderAcrossNodes(t *testing.T) {
	url := os.Getenv("REDIS_TEST_URL")
	if url == "" {
		t.Skip("REDIS_TEST_URL not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	relayed := func(h *realtime.Hub) realtime.Broadcaster {
		write, read := redis.NewClient(opts), redis.NewClient(opts)
		relay := realtime.NewShardedStreamRelay(h, write, read, realtime.ShardedStreamRelayConfig{})
		relay.Start(ctx)
		t.Cleanup(func() { relay.Stop(); cancel(); relay.Wait(); write.Close(); read.Close() })
		return realtime.NewDualWriteBroadcaster(h, relay)
	}
	api, sockets := newAudienceNode(t, relayed), newAudienceNode(t, relayed)
	runChatAudience(t, api, sockets)
}

// TestAutopilotReportForChatIsPrivate covers the second way chat content gets
// into a task: a scheduled run whose output is posted into its creator's chat.
func TestAutopilotReportForChatIsPrivate(t *testing.T) {
	ctx := context.Background()
	f := newDaemonGateFixture(t)
	if _, err := testPool.Exec(ctx, `UPDATE agent SET visibility='workspace' WHERE id=$1`, f.agentID); err != nil {
		t.Fatal(err)
	}
	_, member := gateUser(t, "member")
	node := newAudienceNode(t, func(h *realtime.Hub) realtime.Broadcaster { return h })

	seed := func(deliver bool) (autopilotID, runID, taskID, report string) {
		report = "R-" + uuid.NewString()
		result := `{"output":"` + report + `"}`
		var chat *string
		status := "not_requested"
		if deliver {
			chat, status = &f.sessionID, "delivered"
		}
		autopilotID = gateScan(t, `INSERT INTO autopilot (workspace_id, title, assignee_id, created_by_type, created_by_id, execution_mode, delivery_chat_session_id) VALUES ($1, 'Report', $2, 'member', $3, 'run_only', $4) RETURNING id`, testWorkspaceID, f.agentID, testUserID, chat)
		t.Cleanup(func() { _, _ = testPool.Exec(ctx, `DELETE FROM autopilot WHERE id=$1`, autopilotID) })
		runID = gateScan(t, `INSERT INTO autopilot_run (autopilot_id, source, status, result, delivery_status) VALUES ($1, 'manual', 'completed', $2::jsonb, $3) RETURNING id`, autopilotID, result, status)
		taskID = gateScan(t, `INSERT INTO agent_task_queue (agent_id, autopilot_run_id, runtime_id, status, result, completed_at) VALUES ($1, $2, $3, 'completed', $4::jsonb, now()) RETURNING id`, f.agentID, runID, f.runtimeID, result)
		return
	}
	reads := func(token, autopilotID, runID, report string) (n int) {
		for _, path := range []string{"/api/agents/" + f.agentID + "/tasks", "/api/autopilots/" + autopilotID + "/runs", "/api/autopilots/" + autopilotID + "/runs/" + runID} {
			if strings.Contains(audienceCall(t, node.url, token, "GET", path, nil), report) {
				n++
			}
		}
		return n
	}

	ap, run, task, report := seed(true)
	if got := reads(testToken, ap, run, report); got != 3 {
		t.Errorf("creator reads the report on %d of 3 paths", got)
	}
	if got := reads(member, ap, run, report); got != 0 {
		t.Errorf("member reads a private report on %d paths", got)
	}
	if code, _ := gateCall(t, member, "GET", "/api/tasks/"+task+"/messages", nil, nil); code != http.StatusForbidden {
		t.Errorf("member transcript status = %d, want 403", code)
	}
	if code, _ := gateCall(t, testToken, "GET", "/api/tasks/"+task+"/messages", nil, nil); code != http.StatusOK {
		t.Errorf("creator transcript status = %d, want 200", code)
	}

	cancelShows := func(token, taskID, report string) bool {
		body := audienceCall(t, node.url, token, "POST", "/api/tasks/"+taskID+"/cancel", nil)
		if !strings.Contains(body, taskID) {
			t.Errorf("cancel did not return the task: %.200s", body)
		}
		return strings.Contains(body, report)
	}
	_, admin := gateUser(t, "admin")
	for name, token := range map[string]string{"admin": admin, "member": member} {
		if cancelShows(token, task, report) {
			t.Errorf("%s reads a private report from the cancel response", name)
		}
	}
	if !cancelShows(testToken, task, report) {
		t.Error("creator lost the report in the cancel response")
	}

	// Reports that never go to a chat stay visible to the team.
	ap, run, task, report = seed(false)
	if got := reads(member, ap, run, report); got != 3 {
		t.Errorf("member reads an ordinary report on %d of 3 paths, want 3", got)
	}
	if !cancelShows(member, task, report) {
		t.Error("member lost an ordinary report in the cancel response")
	}

	// A run remembers that its report was meant for a chat, whatever became of
	// the delivery, the setting or the chat itself.
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	type meant struct{ status, ap, run, task, report string }
	var runs []meant
	for _, status := range []string{"pending", "delivered", "suppressed", "blocked", "failed"} {
		m := meant{status: status}
		m.ap, m.run, m.task, m.report = seed(true)
		exec(`UPDATE autopilot_run SET delivery_status=$2 WHERE id=$1`, m.run, status)
		runs = append(runs, m)
	}
	check := func(when string) {
		t.Helper()
		for _, m := range runs {
			if got := reads(member, m.ap, m.run, m.report); got != 0 {
				t.Errorf("%s, %s: member reads the report on %d paths", when, m.status, got)
			}
			if cancelShows(member, m.task, m.report) {
				t.Errorf("%s, %s: member reads the report from the cancel response", when, m.status)
			}
			if got := reads(testToken, m.ap, m.run, m.report); got != 3 {
				t.Errorf("%s, %s: creator reads the report on %d of 3 paths", when, m.status, got)
			}
		}
	}
	check("chat connected")
	exec(`UPDATE autopilot SET delivery_chat_session_id=NULL WHERE id=$1`, runs[0].ap)
	check("delivery switched off")
	audienceCall(t, node.url, testToken, "DELETE", "/api/chat/sessions/"+f.sessionID, nil)
	check("chat deleted")

	// The chat goes away while the run is still working: finishing the run must
	// not relabel it as one that never had a chat. Same for a later retry.
	finish := func(m meant) string {
		queries := db.New(testPool)
		svc := &service.AutopilotService{Queries: queries}
		runRow, err := queries.GetAutopilotRun(ctx, util.MustParseUUID(m.run))
		if err != nil {
			t.Fatal(err)
		}
		apRow, err := queries.GetAutopilot(ctx, runRow.AutopilotID)
		if err != nil {
			t.Fatal(err)
		}
		taskRow, err := queries.GetAgentTask(ctx, util.MustParseUUID(m.task))
		if err != nil {
			t.Fatal(err)
		}
		svc.DeliverRunToChat(ctx, apRow, runRow, taskRow)
		return gateScan(t, `SELECT delivery_status FROM autopilot_run WHERE id=$1`, m.run)
	}
	for _, m := range runs {
		if got := finish(m); got != "blocked" {
			t.Errorf("%s: status after finishing without the chat = %q, want blocked", m.status, got)
		}
	}
	check("finished after chat deletion")
	if got := finish(meant{ap: ap, run: run, task: task}); got != "not_requested" {
		t.Errorf("ordinary run status = %q, want not_requested", got)
	}
}
