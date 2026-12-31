package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// privateBot adds an online private agent owned by O.
func (w *taskTokenWorld) privateBot() string {
	return w.scan(`INSERT INTO agent(workspace_id,name,runtime_mode,runtime_id,visibility,owner_id)
		SELECT workspace_id,'priv','local',runtime_id,'private',owner_id FROM agent WHERE id=$1 RETURNING id`, w.bot["O"])
}

func (w *taskTokenWorld) issueFor(creator, assignee, status string) string {
	id := w.issue(creator)
	w.exec(`UPDATE issue SET assignee_type='agent', assignee_id=$2, status=$3 WHERE id=$1`, id, assignee, status)
	return id
}

func (w *taskTokenWorld) started(agent string) string {
	return w.scan(`SELECT count(*)::text FROM agent_task_queue WHERE agent_id=$1`, agent)
}

func (w *taskTokenWorld) create(token string, body map[string]any) string {
	code, raw := w.call(token, "POST", "/api/issues", body)
	var out struct{ ID string }
	if err := json.Unmarshal([]byte(raw), &out); err != nil || code != http.StatusCreated {
		w.t.Fatalf("create issue: %d %s", code, raw)
	}
	return out.ID
}

// No action by a plain member, or by a bot working for one, may start a private
// agent. Every action must still start it for the owner and the owner's bot.
func TestPrivateAgentStartsOnlyForPeopleWithAccess(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, auditOnly bool) {
		w := newTaskTokenWorld(t)
		priv := w.privateBot()
		tokens := map[string]string{
			"member": w.pat["M"], "bot for member": w.botToken("O", "O", "M"),
			"owner": w.pat["O"], "bot for owner": w.botToken("O", "O", "O"), "bot, requester unknown": w.botToken("O", "O", ""),
		}
		status := func(from, to, method string) func(who, token string) int {
			return func(who, token string) int {
				// The member's own issue, so only the agent check can stop it.
				id := w.issueFor("M", priv, from)
				if method == "batch" {
					code, _ := w.call(token, "POST", "/api/issues/batch-update", map[string]any{"issue_ids": []string{id}, "updates": map[string]any{"status": to}})
					return code
				}
				code, _ := w.call(token, "PUT", "/api/issues/"+id, map[string]any{"status": to})
				return code
			}
		}
		actions := map[string]func(who, token string) int{
			"assign": func(who, token string) int {
				code, _ := w.call(token, "POST", "/api/issues", map[string]any{"title": "assign " + who, "assignee_type": "agent", "assignee_id": priv, "status": "todo"})
				return code
			},
			"mention": func(who, token string) int {
				code, _ := w.call(token, "POST", "/api/issues/"+w.issue("O")+"/comments", map[string]any{"content": "[@priv](mention://agent/" + priv + ") go"})
				return code
			},
			"backlog to todo":        status("backlog", "todo", "single"),
			"backlog to in_progress": status("backlog", "in_progress", "single"),
			"blocked to todo":        status("blocked", "todo", "single"),
			"batch backlog to todo":  status("backlog", "todo", "batch"),
			"rerun": func(who, token string) int {
				code, _ := w.call(token, "POST", "/api/issues/"+w.issueFor("M", priv, "in_progress")+"/rerun", nil)
				return code
			},
			"child done": func(who, token string) int {
				child := w.create(token, map[string]any{"title": "child " + who, "parent_issue_id": w.issueFor("O", priv, "in_progress"), "status": "in_progress"})
				code, body := w.call(token, "PUT", "/api/issues/"+child, map[string]any{"status": "done"})
				if code != http.StatusOK {
					t.Errorf("child done as %s: %d %s", who, code, body)
				}
				return code
			},
		}
		for name, act := range actions {
			for who, token := range tokens {
				if !auditOnly && strings.HasPrefix(name, "batch") && strings.HasPrefix(who, "bot") {
					continue // The enforced route list closes batch updates to every bot.
				}
				before := w.started(priv)
				code := act(who, token)
				ran := w.started(priv) != before
				if want := who != "member" && who != "bot for member"; ran != want {
					t.Errorf("%s as %s: started %v, want %v (status %d)", name, who, ran, want, code)
				}
				w.exec(`UPDATE agent_task_queue SET status='completed' WHERE agent_id=$1`, priv)
			}
		}

		// Moving to todo without an immediate run would leave the issue to the
		// stale-todo sweep, which starts the assignee later.
		for _, body := range []map[string]any{{"status": "todo", "suppress_run": true}, {"status": "todo"}} {
			for who, want := range map[string]int{"member": 403, "bot for member": 403, "owner": 200} {
				if code, raw := w.call(tokens[who], "PUT", "/api/issues/"+w.issueFor("M", priv, "in_review"), body); code != want {
					t.Errorf("in_review to %v as %s: %d %s, want %d", body, who, code, raw, want)
				}
			}
		}
		// Naming an agent as the one being waited for makes a sweep start it.
		for who, want := range map[string]int{"member": 403, "bot for member": 403, "owner": 200, "bot, requester unknown": 200} {
			id := w.issue("M")
			if code, raw := w.call(tokens[who], "PUT", "/api/issues/"+id+"/metadata/waiting_on", map[string]any{"value": "agent:" + priv}); code != want {
				t.Errorf("waiting_on as %s: %d %s, want %d", who, code, raw, want)
			}
			version := w.scan(`SELECT to_char(updated_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM issue WHERE id=$1`, id)
			if code, raw := w.call(tokens[who], "PUT", "/api/issues/"+id, map[string]any{"expected_updated_at": version, "metadata_patch": map[string]any{"waiting_on": "agent:" + priv}}); code != want {
				t.Errorf("waiting_on patch as %s: %d %s, want %d", who, code, raw, want)
			}
		}
		// Public agents and other waits stay available to members.
		if code, raw := w.call(w.pat["M"], "PUT", "/api/issues/"+w.issue("M")+"/metadata/waiting_on", map[string]any{"value": "agent:" + w.bot["O"]}); code != 200 {
			t.Errorf("waiting on public agent: %d %s", code, raw)
		}
		if code, raw := w.call(w.pat["M"], "PUT", "/api/issues/"+w.issueFor("M", w.bot["O"], "backlog"), map[string]any{"status": "todo"}); code != 200 || w.started(w.bot["O"]) == "0" {
			t.Errorf("starting public agent: %d %s", code, raw)
		}
	})
}

// A run started by a finished child acts for whoever finished it.
func TestChildDoneRunKeepsRequester(t *testing.T) {
	w := newTaskTokenWorld(t)
	for token, want := range map[string]string{w.pat["M"]: "M", w.botToken("O", "O", "M"): "M", w.pat["O"]: "O", w.botToken("O", "O", ""): ""} {
		parent := w.issueFor("O", w.bot["N"], "in_progress")
		child := w.create(token, map[string]any{"title": "child of " + parent, "parent_issue_id": parent, "status": "in_progress"})
		if code, body := w.call(token, "PUT", "/api/issues/"+child, map[string]any{"status": "done"}); code != 200 {
			t.Fatalf("done: %d %s", code, body)
		}
		if got := w.who(w.scan(`SELECT initiator_user_id::text FROM agent_task_queue WHERE issue_id=$1`, parent)); got != want {
			t.Errorf("requester = %q, want %q", got, want)
		}
	}
}

// Worker-pool dispatch must pass over private agents the requester cannot use.
func TestPoolDispatchSkipsPrivateAgent(t *testing.T) {
	w := newTaskTokenWorld(t)
	priv := w.privateBot()
	w.exec(`UPDATE agent SET status='offline' WHERE workspace_id=$1`, w.ws)
	w.exec(`UPDATE agent SET status='idle' WHERE id=$1`, priv)
	for _, c := range []struct{ who, token, want string }{{"member", w.pat["M"], "0"}, {"bot for member", w.botToken("O", "O", "M"), "0"}, {"owner", w.pat["O"], "1"}} {
		id := w.create(c.token, map[string]any{"title": "pool " + c.who, "status": "todo", "pool_dispatch": true})
		if got := w.started(priv); got != c.want {
			t.Errorf("%s: private agent started %s, want %s", c.who, got, c.want)
		}
		if got := w.scan(`SELECT assignee_id::text FROM issue WHERE id=$1`, id); (got != "") != (c.want == "1") {
			t.Errorf("%s: assignee %q", c.who, got)
		}
	}
}

// Audit-only spares automation that runs for the token owner. A task known to
// act for someone else is enforced regardless.
func TestAuditOnlyStillEnforcesForOtherRequesters(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "true")
	w := newTaskTokenWorld(t)
	priv := w.privateBot()
	chat := w.chat("O")
	paths := []string{"/api/agents/" + priv, "/api/chat/sessions/" + chat, "/api/tokens", "/api/workspaces/" + w.ws + "/invitations"}
	for _, path := range paths {
		if code, body := w.call(w.botToken("O", "O", "M"), "GET", path, nil); code != 403 && code != 404 {
			t.Errorf("bot for member GET %s: %d %s", path, code, body)
		}
		for _, requester := range []string{"O", ""} {
			if code, body := w.call(w.botToken("O", "O", requester), "GET", path, nil); code == 403 || code == 404 {
				t.Errorf("bot for %q GET %s: %d %s", requester, path, code, body)
			}
		}
	}
	if code, _ := w.call(w.botToken("O", "O", "M"), "DELETE", "/api/workspaces/"+w.ws, nil); code != 403 {
		t.Errorf("bot for member deleted the workspace: %d", code)
	}
}

func TestRecoveryInitiator(t *testing.T) {
	w := newTaskTokenWorld(t)
	priv := w.privateBot()
	q := db.New(testPool)
	svc := &service.TaskService{Queries: q}
	for _, c := range []struct {
		creatorType, creator, agent, want string
		ok                                bool
	}{
		{"member", w.user["M"], w.bot["O"], "M", true},
		{"member", w.user["O"], priv, "O", true},
		{"member", w.user["M"], priv, "", false},
		{"agent", w.bot["M"], priv, "", true},
	} {
		agent, err := q.GetAgent(context.Background(), util.MustParseUUID(c.agent))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := svc.RecoveryInitiator(context.Background(), util.MustParseUUID(w.issue("O")), c.creatorType, util.MustParseUUID(c.creator), agent)
		if name := w.who(util.UUIDToString(got)); name != c.want || ok != c.ok {
			t.Errorf("%s creator: requester %q ok %v, want %q %v", c.creatorType, name, ok, c.want, c.ok)
		}
	}
}

// waitFor makes an issue wait for agent since long ago, as if the owner had set it.
func (w *taskTokenWorld) waitFor(creator, agent, since string) string {
	id := w.issue(creator)
	w.exec(`UPDATE issue SET status='blocked', metadata=jsonb_build_object('waiting_on','agent:'||$2::text,'waiting_since',$3::text,'unblock_condition','owner text','escalation_recalled_at',$3::text) WHERE id=$1`, id, agent, since)
	return id
}

// While a private agent holds the wait, only people who may use it can change
// when it is woken and what it is told.
func TestWaitingKeysOfPrivateAgentAreReserved(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		w := newTaskTokenWorld(t)
		priv := w.privateBot()
		tokens := map[string]string{"member": w.pat["M"], "bot for member": w.botToken("O", "O", "M"), "owner": w.pat["O"], "bot for owner": w.botToken("O", "O", "O")}
		now := nowMinusHoursRFC3339(0)
		for who, token := range tokens {
			refused := who == "member" || who == "bot for member"
			for key, value := range map[string]string{"waiting_on": "agent:" + w.bot["M"], "waiting_since": nowMinusHoursRFC3339(100), "unblock_condition": "do this", "escalation_recalled_at": now, "escalation_other": "x"} {
				for _, how := range []string{"set", "delete", "patch", "patch null"} {
					id := w.waitFor("M", priv, now)
					w.exec(`UPDATE issue SET status='in_progress' WHERE id=$1`, id)
					before := w.scan(`SELECT metadata::text FROM issue WHERE id=$1`, id)
					var code int
					var body string
					switch how {
					case "set":
						code, body = w.call(token, "PUT", "/api/issues/"+id+"/metadata/"+key, map[string]any{"value": value})
					case "delete":
						code, body = w.call(token, "DELETE", "/api/issues/"+id+"/metadata/"+key, nil)
					default:
						var v any = value
						if how == "patch null" {
							v = nil
						}
						version := w.scan(`SELECT to_char(updated_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM issue WHERE id=$1`, id)
						code, body = w.call(token, "PUT", "/api/issues/"+id, map[string]any{"expected_updated_at": version, "metadata_patch": map[string]any{key: v}})
					}
					changed := w.scan(`SELECT metadata::text FROM issue WHERE id=$1`, id) != before
					if refused && (code != 403 || changed) || !refused && code != 200 {
						t.Errorf("%s %s as %s: %d changed %v %s", how, key, who, code, changed, body)
					}
				}
			}
		}
		// Other keys, and waits held by public agents, stay open to members.
		if code, body := w.call(w.pat["M"], "PUT", "/api/issues/"+w.waitFor("M", priv, now)+"/metadata/pr_url", map[string]any{"value": "x"}); code != 200 {
			t.Errorf("unrelated key: %d %s", code, body)
		}
		if code, body := w.call(w.pat["M"], "PUT", "/api/issues/"+w.waitFor("M", w.bot["O"], now)+"/metadata/waiting_since", map[string]any{"value": now}); code != 200 {
			t.Errorf("public holder: %d %s", code, body)
		}
	})
}

// The 48-hour sweep cannot tell who shaped a wait, so it never starts a private
// agent; it queues the wait for routing. Public agents are still recalled.
func TestWaitingRecallNeverStartsPrivateAgent(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		w := newTaskTokenWorld(t)
		priv := w.privateBot()
		old := nowMinusHoursRFC3339(100)
		must := func(token, method, path string, body any) {
			t.Helper()
			if code, raw := w.call(token, method, path, body); code != 200 {
				t.Fatalf("%s %s: %d %s", method, path, code, raw)
			}
		}
		// A member prepares age and text before the owner names the private agent.
		preload := func(creator, token string) string {
			id := w.issue(creator)
			must(token, "PUT", "/api/issues/"+id+"/metadata/waiting_since", map[string]any{"value": old})
			must(token, "PUT", "/api/issues/"+id+"/metadata/unblock_condition", map[string]any{"value": "member text"})
			must(w.pat["O"], "PUT", "/api/issues/"+id+"/metadata/waiting_on", map[string]any{"value": "agent:" + priv})
			must(w.pat["O"], "PUT", "/api/issues/"+id, map[string]any{"status": "blocked"})
			return id
		}
		// A member reopens their finished issue that still names the private agent.
		reopened := w.issue("M")
		w.exec(`UPDATE issue SET status='done', metadata=jsonb_build_object('waiting_on','agent:'||$2::text,'waiting_since',$3::text,'unblock_condition','x') WHERE id=$1`, reopened, priv, old)
		must(w.pat["M"], "PUT", "/api/issues/"+reopened, map[string]any{"status": "blocked"})

		waits := map[string]string{
			"preloaded by member":         preload("M", w.pat["M"]),
			"preloaded by bot for member": preload("O", w.botToken("O", "O", "M")),
			"reopened by member":          reopened,
			"owner's own":                 preload("O", w.pat["O"]),
		}
		public := w.waitFor("M", w.bot["O"], old)
		w.exec(`UPDATE issue SET metadata=metadata-'escalation_recalled_at' WHERE id=$1`, public)

		q := db.New(testPool)
		svc := service.NewTaskService(q, testPool, nil, events.New())
		sweepWaitingRecalls(context.Background(), q, svc)
		sweepWaitingRecalls(context.Background(), q, svc)

		if got := w.started(priv); got != "0" {
			t.Errorf("private agent started %s times", got)
		}
		for name, id := range waits {
			meta := issueMetadataJSON(t, id)
			if meta["waiting_on"] != "router" || meta["escalation_reassigned_from"] != "agent:"+priv || meta["waiting_since"] == old {
				t.Errorf("%s: %v", name, meta)
			}
			if got := w.scan(`SELECT count(*)::text||':'||count(*) FILTER (WHERE content LIKE '%member text%' OR content LIKE '%mention://%')::text FROM comment WHERE issue_id=$1`, id); got != "1:0" {
				t.Errorf("%s: comments %s, want one without member text or mention", name, got)
			}
		}
		if got := w.scan(`SELECT count(*)::text FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, public, w.bot["O"]); got != "1" {
			t.Errorf("public agent recalled %s times, want 1", got)
		}
	})
}

// The stale-todo sweep skips a private agent the issue's creator may not use.
func TestStaleSweepSkipsPrivateAgentWithoutAccess(t *testing.T) {
	for creator, want := range map[string]string{"M": "0", "O": "1"} {
		w := newTaskTokenWorld(t)
		priv := w.privateBot()
		w.exec(`UPDATE agent SET status='idle' WHERE id=$1`, priv)
		id := w.issueFor(creator, priv, "todo")
		w.exec(`UPDATE issue SET updated_at=now()-interval '30 days' WHERE id=$1`, id)
		q := db.New(testPool)
		bus := events.New()
		svc := service.NewIssueService(q, testPool, bus, nil, service.NewTaskService(q, testPool, nil, bus))
		svc.SweepStaleAssigned(context.Background(), util.MustParseUUID(w.ws))
		if got := w.started(priv); got != want {
			t.Errorf("creator %s: started %s, want %s", creator, got, want)
		}
	}
}
