package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// general adds a general_user, who may submit issues and nothing else.
func (w *taskTokenWorld) general() {
	w.user["G"] = w.scan(`INSERT INTO "user"(name,email) VALUES('G',gen_random_uuid()::text||'@example.test') RETURNING id`)
	w.exec(`INSERT INTO member(workspace_id,user_id,role) VALUES($1,$2,'general_user')`, w.ws, w.user["G"])
}

func (w *taskTokenWorld) runtimeOf(bot string) string {
	return w.scan(`SELECT runtime_id FROM agent WHERE id=$1`, w.bot[bot])
}

// Each case is a request made with a bot token: who owns the token, who asked
// for the task, and the status enforcement must answer with.
type requesterCase struct {
	credential, requester string
	want                  int
}

func (w *taskTokenWorld) expect(t *testing.T, method, path string, body any, cases ...requesterCase) {
	t.Helper()
	for _, tc := range cases {
		code, out := w.call(w.botToken("M", tc.credential, tc.requester), method, path, body)
		if code != tc.want {
			t.Errorf("%s %s token=%s requester=%q status=%d want=%d body=%s", method, path, tc.credential, tc.requester, code, tc.want, out)
		}
	}
}

func TestTaskTokenTaskUsageFollowsRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	task := func(bot string) string {
		return w.scan(`INSERT INTO agent_task_queue(agent_id,runtime_id,issue_id,status) SELECT id,runtime_id,$2,'completed' FROM agent WHERE id=$1 RETURNING id`, w.bot[bot], w.issue("O"))
	}
	w.expect(t, "GET", "/api/tasks/"+task("O")+"/usage", nil,
		requesterCase{"O", "O", 200}, requesterCase{"O", "M", 200}, requesterCase{"O", "G", 403})
	w.exec(`UPDATE agent SET visibility='private' WHERE id=$1`, w.bot["N"])
	w.expect(t, "GET", "/api/tasks/"+task("N")+"/usage", nil,
		requesterCase{"O", "O", 200}, requesterCase{"O", "N", 200}, requesterCase{"O", "M", 403}, requesterCase{"O", "", 403})
}

func TestTaskTokenRuntimeReportsFollowRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	for _, report := range []string{"/usage", "/activity"} {
		w.expect(t, "GET", "/api/runtimes/"+w.runtimeOf("N")+report, nil,
			requesterCase{"O", "O", 200}, requesterCase{"O", "N", 200},
			requesterCase{"O", "M", 403}, requesterCase{"M", "O", 403},
			requesterCase{"O", "G", 403}, requesterCase{"O", "", 403})
	}
}

func TestTaskTokenAgentCreateFollowsRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	create := func(credential, requester, runtimeBot, name string, extra map[string]any) (int, string) {
		body := map[string]any{"name": name, "runtime_id": w.runtimeOf(runtimeBot)}
		for k, v := range extra {
			body[k] = v
		}
		return w.call(w.botToken("M", credential, requester), "POST", "/api/agents", body)
	}
	owner := func(name string) string {
		return w.who(w.scan(`SELECT (SELECT owner_id FROM agent WHERE workspace_id=$1 AND name=$2)`, w.ws, name))
	}
	for i, tc := range []struct {
		credential, requester, runtime string
		extra                          map[string]any
		want                           int
	}{
		{"O", "O", "N", nil, 201},
		{"M", "O", "M", nil, 201},
		{"O", "M", "M", nil, 403},
		{"O", "", "O", nil, 403},
		{"M", "O", "N", nil, 403},
		{"O", "O", "O", map[string]any{"custom_env": map[string]string{"K": "v"}}, 403},
	} {
		name := "made" + string(rune('a'+i))
		code, body := create(tc.credential, tc.requester, tc.runtime, name, tc.extra)
		wantOwner := ""
		if tc.want == http.StatusCreated {
			wantOwner = tc.requester
		}
		if got := owner(name); code != tc.want || got != wantOwner {
			t.Errorf("case %d status=%d owner=%q, want %d %q body=%s", i, code, got, tc.want, wantOwner, body)
		}
	}
}

func TestTaskTokenRuntimeProfileListFollowsRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	w.exec(`INSERT INTO runtime_profile(workspace_id,display_name,protocol_family,command_name,fixed_args,created_by) VALUES($1,'p','claude','claude','["--key","fixture-value"]',$2)`, w.ws, w.user["O"])
	path := "/api/workspaces/" + w.ws + "/runtime-profiles"
	w.expect(t, "GET", path, nil, requesterCase{"O", "G", 403}, requesterCase{"O", "", 403})
	code, body := w.call(w.botToken("M", "O", "M"), "GET", path, nil)
	var out struct {
		Profiles []struct {
			FixedArgs []string `json:"fixed_args"`
		} `json:"runtime_profiles"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != 200 || len(out.Profiles) != 1 || len(out.Profiles[0].FixedArgs) != 0 {
		t.Fatalf("list status=%d body=%s", code, body)
	}
}

func TestTaskTokenProjectUpdateFollowsRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	project := w.scan(`INSERT INTO project(workspace_id,title) VALUES($1,'before') RETURNING id`, w.ws)
	path := "/api/projects/" + project
	w.expect(t, "PUT", path, map[string]any{"title": "denied"}, requesterCase{"O", "G", 403}, requesterCase{"O", "", 403})
	if got := w.scan(`SELECT title FROM project WHERE id=$1`, project); got != "before" {
		t.Fatalf("denied update changed title to %q", got)
	}
	w.expect(t, "PUT", path, map[string]any{"title": "after"}, requesterCase{"O", "O", 200}, requesterCase{"O", "M", 200})
	// Deleting and changing resources stay closed to every bot.
	w.expect(t, "DELETE", path, nil, requesterCase{"O", "O", 403})
	w.expect(t, "POST", path+"/resources", map[string]any{}, requesterCase{"O", "O", 403})
}

// A scheduled run's report reaches its creator's chat with enforcement on.
func TestTaskTokenEnforcedAutopilotChatDelivery(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	// The shared test server has no autopilot listeners; delivery needs them.
	bus := events.New()
	registerAutopilotListeners(bus, service.NewAutopilotService(db.New(testPool), testPool, bus, service.NewTaskService(db.New(testPool), testPool, nil, bus)))
	shared := testServer
	testServer = httptest.NewServer(NewRouter(testPool, testHub, bus, analytics.NoopClient{}, nil))
	t.Cleanup(func() { testServer.Close(); testServer = shared })
	w := newTaskTokenWorld(t)
	chat := w.scan(`INSERT INTO chat_session(workspace_id,agent_id,creator_id,title) VALUES($1,$2,$3,'mine') RETURNING id`, w.ws, w.bot["O"], w.user["O"])
	token := w.botToken("O", "O", "O")
	code, body := w.call(token, "POST", "/api/autopilots", map[string]any{"title": "report", "assignee_type": "agent", "assignee_id": w.bot["O"], "execution_mode": "run_only", "delivery_chat_session_id": chat})
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || code != 201 {
		t.Fatalf("create status=%d body=%s", code, body)
	}
	if code, body := w.call(token, "POST", "/api/autopilots/"+created.ID+"/trigger", map[string]any{}); code != 200 {
		t.Fatalf("trigger status=%d body=%s", code, body)
	}
	task := w.scan(`SELECT id FROM agent_task_queue WHERE autopilot_run_id IN (SELECT id FROM autopilot_run WHERE autopilot_id=$1)`, created.ID)
	w.exec(`UPDATE agent_task_queue SET status='running', started_at=now() WHERE id=$1`, task)
	if code, body := w.call(w.pat["O"], "POST", "/api/daemon/tasks/"+task+"/complete", map[string]any{"output": "scheduled report"}); code != 200 {
		t.Fatalf("complete status=%d body=%s", code, body)
	}
	if got := w.scan(`SELECT delivery_status FROM autopilot_run WHERE autopilot_id=$1`, created.ID); got != "delivered" {
		t.Errorf("delivery status=%q", got)
	}
	if got := w.scan(`SELECT count(*)::text FROM chat_message WHERE chat_session_id=$1 AND content LIKE '%scheduled report%'`, chat); got != "1" {
		t.Errorf("delivered messages=%s", got)
	}
}
