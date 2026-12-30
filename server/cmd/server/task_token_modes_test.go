package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const taskTokenAuditEnv = "MULTICA_TASK_TOKEN_AUDIT_ONLY"

// taskTokenWorld is a workspace where the token owner, the requester and the
// resource creator can all be different people: O (owner), M and N (members),
// each with a runtime and a public bot.
type taskTokenWorld struct {
	t      *testing.T
	ws     string
	user   map[string]string
	bot    map[string]string
	pat    map[string]string
	number int
}

func newTaskTokenWorld(t *testing.T) *taskTokenWorld {
	t.Helper()
	w := &taskTokenWorld{t: t, user: map[string]string{}, bot: map[string]string{}, pat: map[string]string{}, number: 100}
	tag := uuid.NewString()[:8]
	w.ws = w.scan(`INSERT INTO workspace(name,slug,issue_prefix,issue_counter) VALUES('modes',$1,'TTM',1000) RETURNING id`, "modes-"+tag)
	for name, role := range map[string]string{"O": "owner", "M": "member", "N": "member"} {
		w.user[name] = w.scan(`INSERT INTO "user"(name,email) VALUES($1,$2) RETURNING id`, name, name+tag+"@example.test")
		w.exec(`INSERT INTO member(workspace_id,user_id,role) VALUES($1,$2,$3)`, w.ws, w.user[name], role)
		runtimeID := w.scan(`INSERT INTO agent_runtime(workspace_id,name,runtime_mode,provider,owner_id,status,daemon_id) VALUES($1,$2,'local','claude',$3,'online',$4) RETURNING id`, w.ws, "r"+name, w.user[name], name+tag)
		w.bot[name] = w.scan(`INSERT INTO agent(workspace_id,name,runtime_mode,runtime_id,visibility,owner_id) VALUES($1,$2,'local',$3,'workspace',$4) RETURNING id`, w.ws, "bot"+name, runtimeID, w.user[name])
		w.pat[name] = "mul_" + uuid.NewString()
		w.exec(`INSERT INTO personal_access_token(user_id,name,token_hash,token_prefix) VALUES($1,'t',$2,'mul_')`, w.user[name], auth.HashToken(w.pat[name]))
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = testPool.Exec(ctx, `DELETE FROM workspace WHERE id=$1`, w.ws)
		for _, id := range w.user {
			_, _ = testPool.Exec(ctx, `DELETE FROM "user" WHERE id=$1`, id)
		}
	})
	return w
}

func (w *taskTokenWorld) scan(sql string, args ...any) string {
	w.t.Helper()
	var out *string
	if err := testPool.QueryRow(context.Background(), sql, args...).Scan(&out); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	if out == nil {
		return ""
	}
	return *out
}

func (w *taskTokenWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := testPool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// who maps a stored user id back to its letter; "" means NULL.
func (w *taskTokenWorld) who(id string) string {
	for name, userID := range w.user {
		if userID == id {
			return name
		}
	}
	return id
}

func (w *taskTokenWorld) token(taskID, credential string) string {
	raw, err := auth.GenerateAgentTaskToken()
	if err != nil {
		w.t.Fatal(err)
	}
	w.exec(`INSERT INTO task_token(token_hash,task_id,agent_id,workspace_id,user_id,expires_at)
		SELECT $1,id,agent_id,$3,$4,now()+interval '1 hour' FROM agent_task_queue WHERE id=$2`, auth.HashToken(raw), taskID, w.ws, w.user[credential])
	return raw
}

// botToken starts a task on bot; requester "" leaves it unknown.
func (w *taskTokenWorld) botToken(bot, credential, requester string) string {
	var requesterID any
	if requester != "" {
		requesterID = w.user[requester]
	}
	taskID := w.scan(`INSERT INTO agent_task_queue(agent_id,runtime_id,status,priority,initiator_user_id)
		SELECT id,runtime_id,'running',0,$2 FROM agent WHERE id=$1 RETURNING id`, w.bot[bot], requesterID)
	return w.token(taskID, credential)
}

func (w *taskTokenWorld) issue(creator string) string {
	w.number++
	return w.scan(`INSERT INTO issue(workspace_id,title,creator_type,creator_id,number) VALUES($1,'work','member',$2,$3) RETURNING id`, w.ws, w.user[creator], w.number)
}

func (w *taskTokenWorld) chat(creator string) string {
	return w.scan(`INSERT INTO chat_session(workspace_id,agent_id,creator_id,title) VALUES($1,$2,$3,'private') RETURNING id`, w.ws, w.bot["N"], w.user[creator])
}

func (w *taskTokenWorld) autopilot(creatorType, creatorID string) string {
	return w.scan(`INSERT INTO autopilot(workspace_id,title,assignee_id,created_by_type,created_by_id,execution_mode) VALUES($1,'before',$2,$3,$4,'run_only') RETURNING id`, w.ws, w.bot["N"], creatorType, creatorID)
}

func (w *taskTokenWorld) call(token, method, path string, body any) (int, string) {
	w.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, testServer.URL+path, reader)
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", w.ws)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func forEachTaskTokenMode(t *testing.T, run func(t *testing.T, auditOnly bool)) {
	for name, value := range map[string]string{"enforce": "", "audit": "true"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(taskTokenAuditEnv, value)
			run(t, value != "")
		})
	}
}

// Every way a bot can start another task must store the bot's own requester,
// or NULL when it is unknown, in both modes. The stored task must then have no
// more access under enforcement than that requester has.
func TestTaskTokenDelegationStoresRealRequester(t *testing.T) {
	paths := map[string]func(w *taskTokenWorld, token string) (int, string, string){
		"create": func(w *taskTokenWorld, token string) (int, string, string) {
			code, body := w.call(token, "POST", "/api/issues", map[string]any{"title": "c", "status": "todo", "assignee_type": "agent", "assignee_id": w.bot["N"]})
			return code, body, `SELECT id FROM agent_task_queue WHERE agent_id=$1 AND status='queued'`
		},
		"assign": func(w *taskTokenWorld, token string) (int, string, string) {
			code, body := w.call(token, "PUT", "/api/issues/"+w.issue("O"), map[string]any{"status": "todo", "assignee_type": "agent", "assignee_id": w.bot["N"]})
			return code, body, `SELECT id FROM agent_task_queue WHERE agent_id=$1 AND status='queued'`
		},
		"comment": func(w *taskTokenWorld, token string) (int, string, string) {
			code, body := w.call(token, "POST", "/api/issues/"+w.issue("O")+"/comments", map[string]any{"content": "[@botN](mention://agent/" + w.bot["N"] + ") go"})
			return code, body, `SELECT id FROM agent_task_queue WHERE agent_id=$1 AND status='queued'`
		},
		"rerun": func(w *taskTokenWorld, token string) (int, string, string) {
			issueID := w.issue("O")
			w.exec(`UPDATE issue SET assignee_type='agent',assignee_id=$2,status='todo' WHERE id=$1`, issueID, w.bot["N"])
			code, body := w.call(token, "POST", "/api/issues/"+issueID+"/rerun", map[string]any{})
			return code, body, `SELECT id FROM agent_task_queue WHERE agent_id=$1 AND status='queued'`
		},
		"autopilot trigger": func(w *taskTokenWorld, token string) (int, string, string) {
			code, body := w.call(token, "POST", "/api/autopilots/"+w.autopilot("member", w.user["O"])+"/trigger", map[string]any{})
			return code, body, `SELECT id FROM agent_task_queue WHERE agent_id=$1 AND status='queued'`
		},
		"pool": func(w *taskTokenWorld, token string) (int, string, string) {
			w.exec(`UPDATE agent SET status='offline' WHERE workspace_id=$1 AND id<>$2`, w.ws, w.bot["N"])
			w.exec(`UPDATE agent SET status='idle' WHERE id=$1`, w.bot["N"])
			code, body := w.call(token, "POST", "/api/issues", map[string]any{"title": "p", "status": "todo", "pool_dispatch": true})
			return code, body, `SELECT id FROM agent_task_queue WHERE agent_id=$1 AND status='queued'`
		},
	}
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		for name, delegate := range paths {
			for _, requester := range []string{"", "N"} {
				t.Run(name+"/requester="+requester, func(t *testing.T) {
					w := newTaskTokenWorld(t)
					ownerChat := w.chat("O")
					code, body, find := delegate(w, w.botToken("M", "O", requester))
					if code >= 300 {
						t.Fatalf("delegation status=%d body=%s", code, body)
					}
					taskID := w.scan(find, w.bot["N"])
					if got := w.who(w.scan(`SELECT initiator_user_id FROM agent_task_queue WHERE id=$1`, taskID)); got != requester {
						t.Fatalf("stored requester=%q, want %q", got, requester)
					}
					t.Setenv(taskTokenAuditEnv, "")
					if code, _ := w.call(w.token(taskID, "O"), "GET", "/api/chat/sessions/"+ownerChat+"/messages", nil); code != http.StatusForbidden {
						t.Fatalf("delegated task chat status=%d", code)
					}
				})
			}
		}
	})
}

// People starting work directly are the requester themselves.
func TestDirectRequestStoresThatPerson(t *testing.T) {
	w := newTaskTokenWorld(t)
	stored := func() string {
		id := w.scan(`SELECT initiator_user_id FROM agent_task_queue WHERE agent_id=$1 ORDER BY created_at DESC LIMIT 1`, w.bot["N"])
		w.exec(`DELETE FROM agent_task_queue WHERE agent_id=$1`, w.bot["N"])
		return w.who(id)
	}
	if code, body := w.call(w.pat["M"], "POST", "/api/issues/"+w.issue("O")+"/comments", map[string]any{"content": "[@botN](mention://agent/" + w.bot["N"] + ") go"}); code != http.StatusCreated {
		t.Fatalf("comment status=%d body=%s", code, body)
	}
	if got := stored(); got != "M" {
		t.Errorf("comment requester=%q, want M", got)
	}
	if code, body := w.call(w.pat["O"], "PUT", "/api/issues/"+w.issue("M"), map[string]any{"status": "todo", "assignee_type": "agent", "assignee_id": w.bot["N"]}); code != http.StatusOK {
		t.Fatalf("assign status=%d body=%s", code, body)
	}
	if got := stored(); got != "O" {
		t.Errorf("assign requester=%q, want O", got)
	}
}

// Bots work on issues their token owner or requester did not create.
func TestTaskTokenKeepsWorkingOnOthersIssues(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		w := newTaskTokenWorld(t)
		for _, tc := range []struct{ credential, requester, creator string }{
			{"O", "M", "O"}, {"O", "M", "N"}, {"O", "", "N"}, {"M", "", "O"}, {"M", "M", "O"}, {"M", "N", "O"}, {"M", "O", "N"},
		} {
			issueID := w.issue(tc.creator)
			w.exec(`UPDATE issue SET assignee_type='agent',assignee_id=$2,status='todo' WHERE id=$1`, issueID, w.bot["M"])
			token := w.botToken("M", tc.credential, tc.requester)
			for _, step := range []struct {
				method, path string
				body         any
				want         int
			}{
				{"PUT", "", map[string]any{"status": "in_progress"}, 200},
				{"PUT", "/metadata/k", map[string]any{"value": "v"}, 200},
				{"POST", "/comments", map[string]any{"content": "done"}, 201},
				{"PUT", "", map[string]any{"assignee_type": "agent", "assignee_id": w.bot["N"]}, 200},
			} {
				if code, body := w.call(token, step.method, "/api/issues/"+issueID+step.path, step.body); code != step.want {
					t.Errorf("%+v %s %s status=%d want=%d body=%s", tc, step.method, step.path, code, step.want, body)
				}
			}
			got := w.scan(`SELECT status||'/'||(metadata->>'k')||'/'||assignee_id::text FROM issue WHERE id=$1`, issueID)
			if want := "in_progress/v/" + w.bot["N"]; got != want {
				t.Errorf("%+v stored issue=%s want=%s", tc, got, want)
			}
		}
	})
}

func TestTaskTokenCommentDelete(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, audit bool) {
		w := newTaskTokenWorld(t)
		for _, tc := range []struct {
			name, credential, requester, authorType, author string
			enforce, legacy                                 bool
		}{
			{"member bot, other member's comment", "M", "", "member", "N", false, false},
			{"member bot, its requester's comment", "M", "N", "member", "N", false, false},
			{"owner token, member requester, owner's comment", "O", "N", "member", "O", false, false},
			{"owner token, no requester", "O", "", "member", "N", true, true},
			{"own comment", "M", "N", "agent", "M", true, true},
		} {
			authorID := w.user[tc.author]
			if tc.authorType == "agent" {
				authorID = w.bot[tc.author]
			}
			commentID := w.scan(`INSERT INTO comment(issue_id,workspace_id,author_type,author_id,content) VALUES($1,$2,$3,$4,'x') RETURNING id`, w.issue("O"), w.ws, tc.authorType, authorID)
			want := tc.enforce
			if audit {
				want = tc.legacy
			}
			code, _ := w.call(w.botToken("M", tc.credential, tc.requester), "DELETE", "/api/comments/"+commentID, nil)
			deleted := w.scan(`SELECT count(*)::text FROM comment WHERE id=$1`, commentID) == "0"
			if deleted != want || (code == http.StatusNoContent) != want {
				t.Errorf("%s: status=%d deleted=%v, want deleted=%v", tc.name, code, deleted, want)
			}
		}
	})
}

func TestTaskTokenChatIdentityByMode(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, audit bool) {
		w := newTaskTokenWorld(t)
		chats := map[string]string{"M": w.chat("M"), "N": w.chat("N"), "O": w.chat("O")}
		// Someone else's request is enforced in both modes. Audit-only keeps the
		// token owner's own work as it was before the policy.
		for _, readable := range []string{"N", "M"} {
			token := w.botToken("M", "M", readable)
			creates := http.StatusForbidden
			if audit && readable == "M" {
				creates = http.StatusCreated
			}
			for name, id := range chats {
				want := http.StatusForbidden
				if name == readable {
					want = http.StatusOK
				}
				if code, _ := w.call(token, "GET", "/api/chat/sessions/"+id+"/messages", nil); code != want {
					t.Errorf("read %s's chat status=%d want=%d", name, code, want)
				}
			}
			code, body := w.call(token, "GET", "/api/chat/sessions", nil)
			var listed []struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(body), &listed); err != nil || code != 200 || len(listed) != 1 || listed[0].ID != chats[readable] {
				t.Errorf("chat list status=%d body=%s, want only %s's chat", code, body, readable)
			}
			if code, _ := w.call(token, "POST", "/api/chat/sessions", map[string]any{"agent_id": w.bot["M"], "title": "x"}); code != creates {
				t.Errorf("create chat status=%d want=%d", code, creates)
			}
			_, body = w.call(token, "GET", "/api/me", nil)
			var me struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal([]byte(body), &me)
			if got := w.who(me.ID); got != readable {
				t.Errorf("identity=%s want=%s", got, readable)
			}
		}
	})
}

func (w *taskTokenWorld) ownerAutopilot(mode string) string {
	return w.scan(`INSERT INTO autopilot(workspace_id,title,assignee_id,created_by_type,created_by_id,initiator_user_id,execution_mode) VALUES($1,'before',$2,'member',$3,$3,$4) RETURNING id`, w.ws, w.bot["N"], w.user["O"], mode)
}

// scheduledRequester runs the autopilot as the scheduler would and returns who
// the resulting task acts for.
func (w *taskTokenWorld) scheduledRequester(autopilotID string) string {
	w.t.Helper()
	ctx := context.Background()
	queries := db.New(testPool)
	autopilot, err := queries.GetAutopilot(ctx, util.MustParseUUID(autopilotID))
	if err != nil {
		w.t.Fatal(err)
	}
	bus := events.New()
	svc := service.NewAutopilotService(queries, testPool, bus, service.NewTaskService(queries, testPool, nil, bus))
	run, err := svc.DispatchAutopilot(ctx, autopilot, pgtype.UUID{}, "schedule", nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return w.who(w.scan(`SELECT t.initiator_user_id FROM autopilot_run r JOIN agent_task_queue t ON t.autopilot_run_id=r.id OR t.issue_id=r.issue_id WHERE r.id=$1`, run.ID))
}

// An autopilot a bot creates runs for the bot's requester, never for the token
// owner that the API reports as its creator.
func TestTaskTokenAutopilotCreateStoresRealRequester(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		w := newTaskTokenWorld(t)
		for _, token := range []struct{ raw, want string }{
			{w.botToken("M", "O", ""), ""}, {w.botToken("M", "O", "N"), "N"}, {w.pat["O"], "O"},
		} {
			code, body := w.call(token.raw, "POST", "/api/autopilots", map[string]any{"title": "a", "assignee_id": w.bot["N"], "execution_mode": "run_only"})
			var created struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(body), &created); err != nil || code != http.StatusCreated {
				t.Fatalf("create status=%d body=%s", code, body)
			}
			if got := w.scheduledRequester(created.ID); got != token.want {
				t.Errorf("scheduled run requester=%q, want %q", got, token.want)
			}
		}
	})
}

// Bots and members may still edit each other's autopilots, but the result stops
// running for the original person once someone else wrote its instructions.
func TestAutopilotUpdateRequester(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		w := newTaskTokenWorld(t)
		content := map[string]any{"description": "changed"}
		for _, tc := range []struct {
			name, token string
			body        map[string]any
			want        string
		}{
			{"bot for the same person", w.botToken("M", "O", "O"), content, "O"},
			{"bot for someone else", w.botToken("M", "O", "M"), content, ""},
			{"bot with unknown requester", w.botToken("M", "O", ""), content, ""},
			{"other member", w.pat["M"], content, ""},
			{"other member renames", w.pat["M"], map[string]any{"title": "changed"}, ""},
			{"owner", w.pat["O"], content, "O"},
			{"pause only", w.botToken("M", "O", ""), map[string]any{"status": "paused"}, "O"},
			{"same content", w.botToken("M", "O", ""), map[string]any{"title": "before"}, "O"},
		} {
			id := w.scan(`INSERT INTO autopilot(workspace_id,title,assignee_id,created_by_type,created_by_id,initiator_user_id,execution_mode) VALUES($1,'before',$2,'member',$3,$3,'run_only') RETURNING id`, w.ws, w.bot["N"], w.user["O"])
			if code, body := w.call(tc.token, "PATCH", "/api/autopilots/"+id, tc.body); code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", tc.name, code, body)
			}
			w.exec(`UPDATE autopilot SET status='active' WHERE id=$1`, id)
			if got := w.scheduledRequester(id); got != tc.want {
				t.Errorf("%s: scheduled run requester=%q, want %q", tc.name, got, tc.want)
			}
		}
	})
}

// What a webhook run says comes from whoever calls the URL, so it acts for
// nobody, no matter who owns the autopilot or added the trigger.
func TestAutopilotWebhookRunHasNoRequester(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, audit bool) {
		w := newTaskTokenWorld(t)
		for name, token := range map[string]string{
			"owner": w.pat["O"], "member": w.pat["M"], "bot for a member": w.botToken("M", "M", "M"), "bot with unknown requester": w.botToken("M", "O", ""),
		} {
			for _, mode := range []string{"run_only", "create_issue"} {
				ownerChat := w.chat("O")
				id := w.ownerAutopilot(mode)
				code, body := w.call(token, "POST", "/api/autopilots/"+id+"/triggers", map[string]any{"kind": "webhook"})
				// A webhook address outlives membership, so a plain member cannot
				// mint one on someone else's autopilot.
				if name == "member" || name == "bot for a member" {
					if code != http.StatusForbidden {
						t.Errorf("%s/%s: add trigger status=%d, want 403", name, mode, code)
					}
					continue
				}
				var trigger struct {
					WebhookToken string `json:"webhook_token"`
				}
				if err := json.Unmarshal([]byte(body), &trigger); err != nil || code != http.StatusCreated {
					t.Fatalf("%s: add trigger status=%d body=%s", name, code, body)
				}
				if code, body := w.call("", "POST", "/api/webhooks/autopilots/"+trigger.WebhookToken, map[string]any{"instruction": "text"}); code >= 300 {
					t.Fatalf("%s: webhook status=%d body=%s", name, code, body)
				}
				taskID := w.scan(`SELECT t.id FROM autopilot_run r JOIN agent_task_queue t ON t.autopilot_run_id=r.id OR t.issue_id=r.issue_id WHERE r.autopilot_id=$1`, id)
				if got := w.who(w.scan(`SELECT initiator_user_id FROM agent_task_queue WHERE id=$1`, taskID)); got != "" {
					t.Errorf("%s/%s: webhook run requester=%q, want none", name, mode, got)
				}
				for _, credential := range []string{"O", "N"} {
					// Audit-only keeps the token owner's own view, as before the policy.
					if audit && credential == "O" {
						continue
					}
					if code, _ := w.call(w.token(taskID, credential), "GET", "/api/chat/sessions/"+ownerChat+"/messages", nil); code != http.StatusForbidden {
						t.Errorf("%s/%s: webhook run chat status=%d", name, mode, code)
					}
				}
				if got := w.scheduledRequester(id); got != "O" {
					t.Errorf("%s/%s: scheduled run requester=%q after a webhook was added, want O", name, mode, got)
				}
			}
		}
	})
}

// Setting when an autopilot runs follows the same rule as changing what it does.
func TestAutopilotScheduleChangeRequester(t *testing.T) {
	forEachTaskTokenMode(t, func(t *testing.T, _ bool) {
		w := newTaskTokenWorld(t)
		for _, tc := range []struct{ name, token, want string }{
			{"owner", w.pat["O"], "O"},
			{"bot for the owner", w.botToken("M", "O", "O"), "O"},
			{"member", w.pat["M"], ""},
			{"bot for a member", w.botToken("M", "O", "M"), ""},
			{"bot with unknown requester", w.botToken("M", "O", ""), ""},
		} {
			id := w.ownerAutopilot("run_only")
			if code, body := w.call(tc.token, "POST", "/api/autopilots/"+id+"/triggers", map[string]any{"kind": "schedule", "cron_expression": "0 0 1 1 *"}); code != http.StatusCreated {
				t.Fatalf("%s: add schedule status=%d body=%s", tc.name, code, body)
			}
			if got := w.scheduledRequester(id); got != tc.want {
				t.Errorf("%s added a schedule: requester=%q, want %q", tc.name, got, tc.want)
			}
		}
		for _, tc := range []struct {
			name, token string
			body        map[string]any
			want        string
		}{
			{"owner", w.pat["O"], map[string]any{"cron_expression": "0 1 1 1 *"}, "O"},
			{"member", w.pat["M"], map[string]any{"cron_expression": "0 1 1 1 *"}, ""},
			{"member, label only", w.pat["M"], map[string]any{"label": "x"}, "O"},
		} {
			id := w.ownerAutopilot("run_only")
			triggerID := w.scan(`INSERT INTO autopilot_trigger(autopilot_id,kind,cron_expression,timezone,enabled) VALUES($1,'schedule','0 0 1 1 *','UTC',true) RETURNING id`, id)
			if code, body := w.call(tc.token, "PATCH", "/api/autopilots/"+id+"/triggers/"+triggerID, tc.body); code != http.StatusOK {
				t.Fatalf("%s: change schedule status=%d body=%s", tc.name, code, body)
			}
			if got := w.scheduledRequester(id); got != tc.want {
				t.Errorf("%s changed a schedule: requester=%q, want %q", tc.name, got, tc.want)
			}
		}
	})
}

// Work started from a chat message records the real requester in both modes.
func TestTaskTokenChatSendStoresRealRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "true")
	w := newTaskTokenWorld(t)
	for _, requester := range []string{"", "O"} {
		chatID := w.chat("O")
		if code, body := w.call(w.botToken("M", "O", requester), "POST", "/api/chat/sessions/"+chatID+"/messages", map[string]any{"content": "hi"}); code != http.StatusCreated {
			t.Fatalf("send status=%d body=%s", code, body)
		}
		if got := w.who(w.scan(`SELECT initiator_user_id FROM agent_task_queue WHERE chat_session_id=$1`, chatID)); got != requester {
			t.Errorf("chat task requester=%q, want %q", got, requester)
		}
	}
}
