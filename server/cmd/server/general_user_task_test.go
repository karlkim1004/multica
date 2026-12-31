package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// issueToken starts a task on bot about issue and returns its token and id.
func (w *taskTokenWorld) issueToken(bot, credential, requester, issue string) (token, task string) {
	var requesterID any
	if requester != "" {
		requesterID = w.user[requester]
	}
	task = w.scan(`INSERT INTO agent_task_queue(agent_id,runtime_id,status,priority,initiator_user_id,issue_id)
		SELECT id,runtime_id,'running',0,$2,$3 FROM agent WHERE id=$1 RETURNING id`, w.bot[bot], requesterID, issue)
	return w.token(task, credential), task
}

func (w *taskTokenWorld) comment(issue, authorType, author string) string {
	return w.scan(`INSERT INTO comment(issue_id,workspace_id,author_type,author_id,content) VALUES($1,$2,$3,$4,'note') RETURNING id`, issue, w.ws, authorType, author)
}

func (w *taskTokenWorld) attachment(issue, comment any) string {
	return w.scan(`INSERT INTO attachment(workspace_id,issue_id,comment_id,uploader_type,uploader_id,filename,url,content_type,size_bytes)
		VALUES($1,$2,$3,'member',$4,'a.txt',$5,'text/plain',1) RETURNING id`, w.ws, issue, comment, w.user["O"], "/uploads/workspaces/"+w.ws+"/"+uuid.NewString()+".txt")
}

func (w *taskTokenWorld) upload(token string, fields map[string]string) (int, string) {
	w.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("file", "a.txt")
	_, _ = part.Write([]byte("x"))
	for k, v := range fields {
		_ = form.WriteField(k, v)
	}
	_ = form.Close()
	req, _ := http.NewRequest("POST", testServer.URL+"/api/upload-file", &body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// generalUserRoute describes one route of the task-token allowlist: what a task
// for a general_user gets on its own issue and on anything else. own is 0 when
// the route has no form that belongs to the task's issue.
type generalUserRoute struct {
	own, other int
	body       any
}

const (
	denied = http.StatusForbidden
	okay   = http.StatusOK
)

var generalUserRoutes = map[string]generalUserRoute{
	"POST /api/issues/":                      {other: http.StatusCreated, body: map[string]any{"title": "submitted"}},
	"GET /api/issues/{id}/":                  {own: okay, other: denied},
	"PUT /api/issues/{id}/":                  {own: okay, other: denied, body: map[string]any{"status": "in_progress"}},
	"GET /api/issues/{id}/comments":          {own: okay, other: denied},
	"POST /api/issues/{id}/comments":         {own: http.StatusCreated, other: denied, body: map[string]any{"content": "hello"}},
	"GET /api/issues/{id}/attachments":       {own: okay, other: denied},
	"GET /api/issues/{id}/metadata":          {own: okay, other: denied},
	"PUT /api/issues/{id}/metadata/{key}":    {own: okay, other: denied, body: map[string]any{"value": "v"}},
	"DELETE /api/issues/{id}/metadata/{key}": {own: okay, other: denied},
	// Reaches the handler, which then refuses an issue without a squad.
	"POST /api/issues/{id}/squad-evaluated": {own: http.StatusBadRequest, other: denied, body: map[string]any{"outcome": "action"}},

	"GET /api/issues/{id}/timeline":                    {own: denied, other: denied},
	"GET /api/issues/{id}/children":                    {own: denied, other: denied},
	"GET /api/issues/{id}/labels":                      {own: denied, other: denied},
	"POST /api/issues/{id}/labels":                     {own: denied, other: denied, body: map[string]any{"label_id": "{labelId}"}},
	"DELETE /api/issues/{id}/labels/{labelId}":         {own: denied, other: denied},
	"GET /api/issues/{id}/pull-requests":               {own: denied, other: denied},
	"GET /api/issues/{id}/task-runs":                   {own: denied, other: denied},
	"GET /api/issues/{id}/usage":                       {own: denied, other: denied},
	"GET /api/issues/{id}/subscribers":                 {own: denied, other: denied},
	"POST /api/issues/{id}/subscribe":                  {own: denied, other: denied, body: map[string]any{}},
	"POST /api/issues/{id}/rerun":                      {own: denied, other: denied, body: map[string]any{}},
	"GET /api/issues/":                                 {other: denied},
	"GET /api/issues/search":                           {other: denied},
	"GET /api/issues/child-progress":                   {other: denied},
	"GET /api/issues/children":                         {other: denied},
	"GET /api/issues/grouped":                          {other: denied},
	"GET /api/attachments/{id}":                        {own: okay, other: denied},
	"GET /api/attachments/{id}/download":               {own: okay, other: denied},
	"GET /api/attachments/{id}/content":                {own: okay, other: denied},
	"PUT /api/comments/{commentId}/":                   {own: denied, other: denied, body: map[string]any{"content": "edited"}},
	"DELETE /api/comments/{commentId}/":                {own: denied, other: denied},
	"POST /api/comments/{commentId}/resolve":           {own: denied, other: denied},
	"DELETE /api/comments/{commentId}/resolve":         {own: denied, other: denied},
	"GET /api/tasks/{taskId}/messages":                 {own: denied, other: denied},
	"GET /api/tasks/{taskId}/usage":                    {own: denied, other: denied},
	"POST /api/tasks/{taskId}/cancel":                  {own: denied, other: denied},
	"POST /api/scheduling-tasks":                       {other: denied, body: map[string]any{}},
	"GET /api/agents/":                                 {other: denied},
	"POST /api/agents/":                                {other: denied, body: map[string]any{"name": "made", "runtime_id": "{runtimeId}"}},
	"GET /api/agents/{id}/":                            {other: denied},
	"PUT /api/agents/{id}/":                            {other: denied, body: map[string]any{"description": "changed"}},
	"GET /api/agents/{id}/skills":                      {other: denied},
	"GET /api/agents/{id}/tasks":                       {other: denied},
	"GET /api/labels/":                                 {other: denied},
	"GET /api/labels/{id}/":                            {other: denied},
	"GET /api/runtimes/":                               {other: denied},
	"GET /api/runtimes/{runtimeId}/usage":              {other: denied},
	"GET /api/runtimes/{runtimeId}/activity":           {other: denied},
	"GET /api/workspaces/":                             {other: denied},
	"GET /api/workspaces/{id}/":                        {other: denied},
	"GET /api/workspaces/{id}/members":                 {other: denied},
	"GET /api/workspaces/{id}/runtime-profiles":        {other: denied},
	"GET /api/squads/":                                 {other: denied},
	"GET /api/squads/{id}/":                            {other: denied},
	"GET /api/squads/{id}/members":                     {other: denied},
	"GET /api/skills/":                                 {other: denied},
	"GET /api/skills/search":                           {other: denied},
	"GET /api/skills/{id}/":                            {other: denied},
	"GET /api/skills/{id}/files":                       {other: denied},
	"GET /api/projects/search":                         {other: denied},
	"GET /api/projects/":                               {other: denied},
	"POST /api/projects/":                              {other: denied, body: map[string]any{"title": "made"}},
	"GET /api/projects/{id}/":                          {other: denied},
	"PUT /api/projects/{id}/":                          {other: denied, body: map[string]any{"title": "changed"}},
	"GET /api/projects/{id}/resources":                 {other: denied},
	"GET /api/autopilots/":                             {other: denied},
	"POST /api/autopilots/":                            {other: denied, body: map[string]any{"title": "made", "assignee_type": "agent", "assignee_id": "{agentId}", "execution_mode": "run_only"}},
	"GET /api/autopilots/{id}/":                        {other: denied},
	"PATCH /api/autopilots/{id}/":                      {other: denied, body: map[string]any{"title": "changed"}},
	"POST /api/autopilots/{id}/trigger":                {other: denied, body: map[string]any{}},
	"POST /api/autopilots/{id}/triggers":               {other: denied, body: map[string]any{"kind": "schedule", "cron_expression": "0 3 * * *"}},
	"PATCH /api/autopilots/{id}/triggers/{triggerId}/": {other: denied, body: map[string]any{"label": "changed"}},
	"GET /api/autopilots/{id}/runs":                    {other: denied},
	"GET /api/autopilots/{id}/runs/{runId}":            {other: denied},
	"GET /api/chat/sessions/":                          {other: denied},
	"GET /api/chat/sessions/{sessionId}/":              {other: denied},
	"GET /api/chat/sessions/{sessionId}/messages":      {other: denied},
	"GET /api/chat/sessions/{sessionId}/messages/page": {other: denied},
	// The caller's own profile, open to every signed-in user.
	"GET /api/me": {other: okay},
	// Multipart; see TestGeneralUserTaskUpload.
	"POST /api/upload-file": {},
}

// Every route open to task tokens must state what a task working for a
// general_user gets from it, and answer that way. The same request made for
// the owner shows that the refusal is about the requester.
func TestGeneralUserTaskRouteTable(t *testing.T) {
	for _, mode := range []string{"", "true"} {
		t.Run("audit="+mode, func(t *testing.T) {
			t.Setenv(taskTokenAuditEnv, mode)
			registered := map[string]bool{}
			router := NewRouter(testPool, testHub, nil, analytics.NoopClient{}, nil)
			if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
				// Requests may leave out the trailing slash chi registers.
				if middleware.TaskTokenRouteAllowed(method, route) || middleware.TaskTokenRouteAllowed(method, strings.TrimSuffix(route, "/")) {
					registered[method+" "+route] = true
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for route := range registered {
				if _, ok := generalUserRoutes[route]; !ok {
					t.Errorf("no expectation for %s", route)
				}
			}
			names := make([]string, 0, len(generalUserRoutes))
			for route := range generalUserRoutes {
				if !registered[route] {
					t.Errorf("expectation for unknown route %s", route)
				}
				names = append(names, route)
			}
			sort.Strings(names)
			for _, name := range names {
				if name != "POST /api/upload-file" {
					checkGeneralUserRoute(t, name, generalUserRoutes[name])
				}
			}
		})
	}
}

func checkGeneralUserRoute(t *testing.T, name string, route generalUserRoute) {
	t.Helper()
	method, pattern, _ := strings.Cut(name, " ")
	call := func(requester string, own bool) (int, string) {
		w := newTaskTokenWorld(t)
		w.general()
		mine, theirs := w.issue("G"), w.issue("O")
		token, task := w.issueToken("M", "O", requester, mine)
		issue := theirs
		if own {
			issue = mine
		} else {
			_, task = w.issueToken("N", "O", "O", theirs)
		}
		id := issue
		path, _, _ := strings.Cut(strings.TrimPrefix(pattern, "/api/"), "/")
		autopilot := w.autopilot("member", w.user["O"])
		switch path {
		case "attachments":
			id = w.attachment(issue, nil)
			w.storeFile(id)
		case "agents":
			id = w.bot["O"]
		case "labels":
			id = w.label()
		case "workspaces":
			id = w.ws
		case "squads":
			id = w.scan(`INSERT INTO squad(workspace_id,name,leader_id,creator_id) VALUES($1,'s',$2,$3) RETURNING id`, w.ws, w.bot["O"], w.user["O"])
		case "skills":
			id = w.scan(`INSERT INTO skill(workspace_id,name,created_by) VALUES($1,'s',$2) RETURNING id`, w.ws, w.user["O"])
		case "projects":
			id = w.scan(`INSERT INTO project(workspace_id,title) VALUES($1,'before') RETURNING id`, w.ws)
		case "autopilots":
			id = autopilot
		}
		fill := strings.NewReplacer("{id}", id, "{key}", "k", "{labelId}", w.label(), "{taskId}", task,
			"{commentId}", w.comment(issue, "agent", w.bot["M"]), "{runtimeId}", w.runtimeOf("O"), "{agentId}", w.bot["O"],
			"{sessionId}", w.chat("O"),
			"{triggerId}", w.scan(`INSERT INTO autopilot_trigger(autopilot_id,kind,cron_expression) VALUES($1,'schedule','0 3 * * *') RETURNING id`, autopilot),
			"{runId}", w.scan(`INSERT INTO autopilot_run(autopilot_id,source,status) VALUES($1,'manual','completed') RETURNING id`, autopilot))
		body := route.body
		if fields, ok := body.(map[string]any); ok {
			filled := map[string]any{}
			for k, v := range fields {
				if s, ok := v.(string); ok {
					v = fill.Replace(s)
				}
				filled[k] = v
			}
			body = filled
		}
		target := strings.TrimSuffix(fill.Replace(pattern), "/")
		switch pattern {
		case "/api/issues/search", "/api/skills/search", "/api/projects/search":
			target += "?q=work"
		case "/api/issues/children":
			target += "?parent_ids=" + theirs
		case "/api/issues/grouped":
			target += "?group_by=assignee"
		}
		return w.call(token, method, target, body)
	}
	ownCode := "-"
	if route.own != 0 {
		code, body := call("G", true)
		ownCode = fmt.Sprint(code)
		if code != route.own {
			t.Errorf("%s own issue: %d, want %d: %s", name, code, route.own, body)
		}
	}
	code, body := call("G", false)
	if code != route.other {
		t.Errorf("%s: %d, want %d: %s", name, code, route.other, body)
	}
	if pattern == "/api/skills/search" {
		return // For everyone else this asks an external catalog.
	}
	control, controlBody := call("O", false)
	if control == denied && !strings.HasPrefix(pattern, "/api/comments/") {
		t.Errorf("%s for the owner: %d: %s", name, control, controlBody)
	}
	t.Logf("| %s | %s | %d | %d |", name, ownCode, code, control)
}

func (w *taskTokenWorld) label() string {
	return w.scan(`INSERT INTO issue_label(workspace_id,name,color) VALUES($1,$2,'#111111') RETURNING id`, w.ws, uuid.NewString()[:8])
}

// storeFile writes the bytes behind an attachment to the local store.
func (w *taskTokenWorld) storeFile(id string) {
	w.t.Helper()
	dir := os.Getenv("LOCAL_UPLOAD_DIR")
	if dir == "" {
		dir = "./data/uploads"
	}
	file := filepath.Join(dir, strings.TrimPrefix(w.scan(`SELECT url FROM attachment WHERE id=$1`, id), "/uploads/"))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(file)) })
}

func TestGeneralUserTaskUpload(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	mine, theirs := w.issue("G"), w.issue("O")
	general, _ := w.issueToken("M", "O", "G", mine)
	owner, _ := w.issueToken("M", "O", "O", mine)
	for _, tc := range []struct {
		name          string
		fields        map[string]string
		general, want int
	}{
		{"unattached", nil, okay, okay},
		{"own issue", map[string]string{"issue_id": mine}, okay, okay},
		{"other issue", map[string]string{"issue_id": theirs}, denied, okay},
		{"own comment", map[string]string{"comment_id": w.comment(mine, "member", w.user["O"])}, okay, okay},
		{"other comment", map[string]string{"comment_id": w.comment(theirs, "member", w.user["O"])}, denied, okay},
		{"another person's chat", map[string]string{"chat_session_id": w.chat("O")}, denied, okay},
		{"general_user's chat", map[string]string{"chat_session_id": w.chat("G")}, denied, 0},
	} {
		if code, body := w.upload(general, tc.fields); code != tc.general {
			t.Errorf("%s for general_user: %d, want %d: %s", tc.name, code, tc.general, body)
		}
		if tc.want == 0 {
			continue
		}
		if code, body := w.upload(owner, tc.fields); code != tc.want {
			t.Errorf("%s for owner: %d, want %d: %s", tc.name, code, tc.want, body)
		}
	}
	w.t.Cleanup(func() { _ = os.RemoveAll(filepath.Join("data", "uploads", "workspaces", w.ws)) })
}

// Files are reachable by three paths; all follow the issue they belong to.
func TestGeneralUserTaskAttachmentPaths(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	mine, theirs := w.issue("G"), w.issue("O")
	token, _ := w.issueToken("M", "O", "G", mine)
	for name, tc := range map[string]struct {
		id   string
		want int
	}{
		"own comment":   {w.attachment(nil, w.comment(mine, "member", w.user["O"])), okay},
		"other comment": {w.attachment(nil, w.comment(theirs, "member", w.user["O"])), denied},
		"other issue":   {w.attachment(theirs, nil), denied},
		"unattached":    {w.attachment(nil, nil), denied},
	} {
		w.storeFile(tc.id)
		for _, path := range []string{"/api/attachments/" + tc.id, "/api/attachments/" + tc.id + "/download", w.scan(`SELECT url FROM attachment WHERE id=$1`, tc.id)} {
			if code, body := w.call(token, "GET", path, nil); code != tc.want {
				t.Errorf("%s %s: %d, want %d: %s", name, path, code, tc.want, body)
			}
		}
	}
}

// On its own issue the task reports progress; it does not rewrite the issue or
// move it. Issue identifiers and ids are judged alike.
func TestGeneralUserTaskIssueUpdateFields(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	mine, theirs := w.issue("G"), w.issue("O")
	project := w.scan(`INSERT INTO project(workspace_id,title) VALUES($1,'p') RETURNING id`, w.ws)
	token, _ := w.issueToken("M", "O", "G", mine)
	key := func(id string) string {
		return "/api/issues/TTM-" + w.scan(`SELECT number::text FROM issue WHERE id=$1`, id)
	}
	for _, tc := range []struct {
		path string
		body map[string]any
		want int
	}{
		{"/api/issues/" + mine, map[string]any{"status": "in_review"}, okay},
		{key(mine), map[string]any{"status": "in_progress"}, okay},
		{key(theirs), map[string]any{"status": "in_progress"}, denied},
		{"/api/issues/" + mine, map[string]any{"title": "t"}, denied},
		{"/api/issues/" + mine, map[string]any{"status": "todo", "Title": "t"}, denied},
		{"/api/issues/" + mine, map[string]any{"description": "d"}, denied},
		{"/api/issues/" + mine, map[string]any{"parent_issue_id": theirs}, denied},
		{"/api/issues/" + mine, map[string]any{"project_id": project}, denied},
		{"/api/issues/" + mine, map[string]any{"attachment_ids": []string{}}, denied},
		// Last: handing the issue over ends this task.
		{"/api/issues/" + mine, map[string]any{"assignee_type": "agent", "assignee_id": w.bot["N"]}, okay},
	} {
		if code, body := w.call(token, "PUT", tc.path, tc.body); code != tc.want {
			t.Errorf("%v on %s: %d, want %d: %s", tc.body, tc.path, code, tc.want, body)
		}
	}
	if got := w.who(w.scan(`SELECT initiator_user_id FROM agent_task_queue WHERE agent_id=$1 AND issue_id=$2`, w.bot["N"], mine)); got != "G" {
		t.Errorf("handed-off run acts for %q, want G", got)
	}
}

// A new issue may not be hung under, or reveal, an issue the submitter cannot
// read. This holds for the general_user and for a task working for them.
func TestGeneralUserIssueCreateStaysWithinOwnIssues(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	w.pat["G"] = "mul_" + uuid.NewString()
	w.exec(`INSERT INTO personal_access_token(user_id,name,token_hash,token_prefix) VALUES($1,'t',$2,'mul_')`, w.user["G"], auth.HashToken(w.pat["G"]))
	mine, theirs := w.issue("G"), w.issue("O")
	w.exec(`UPDATE issue SET title='hidden title', description='hidden text', status='todo' WHERE id=$1`, theirs)
	general, _ := w.issueToken("M", "O", "G", mine)
	owner, _ := w.issueToken("M", "O", "O", mine)
	for who, token := range map[string]string{"task": general, "person": w.pat["G"], "owner task": owner} {
		wantOther, wantHidden := denied, true
		if who == "owner task" {
			wantOther, wantHidden = http.StatusCreated, false
		}
		if code, body := w.call(token, "POST", "/api/issues", map[string]any{"title": "a " + who, "parent_issue_id": mine}); code != http.StatusCreated {
			t.Errorf("%s under own issue: %d %s", who, code, body)
		}
		if code, body := w.call(token, "POST", "/api/issues", map[string]any{"title": "b " + who, "parent_issue_id": theirs}); code != wantOther {
			t.Errorf("%s under another issue: %d, want %d: %s", who, code, wantOther, body)
		}
		code, body := w.call(token, "POST", "/api/issues", map[string]any{"title": "hidden title"})
		if hidden := !strings.Contains(body, "hidden text") && !strings.Contains(body, theirs); code != http.StatusConflict || hidden != wantHidden {
			t.Errorf("%s duplicate title: %d hidden=%v, want 409 hidden=%v: %s", who, code, hidden, wantHidden, body)
		}
	}
}

// The restriction is about the requester: everyone else's tasks, and tasks
// without a known requester, keep working beyond their own issue. A task owned
// by a general_user is limited whoever asked.
func TestGeneralUserTaskLimitFollowsPeople(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	w.general()
	path := "/api/issues/" + w.issue("O") + "/timeline"
	w.expect(t, "GET", path, nil,
		requesterCase{"O", "O", 200}, requesterCase{"O", "M", 200}, requesterCase{"M", "O", 200}, requesterCase{"O", "", 200},
		requesterCase{"O", "G", 403}, requesterCase{"G", "O", 403}, requesterCase{"G", "G", 403}, requesterCase{"G", "", 403})
	// A task that is not about an issue has no issue of its own.
	w.expect(t, "GET", strings.TrimSuffix(path, "/timeline"), nil, requesterCase{"O", "G", 403})
}

// Another person's chat run is not readable through its usage.
func TestTaskTokenTaskUsageRefusesOthersChat(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	task := w.scan(`INSERT INTO agent_task_queue(agent_id,runtime_id,chat_session_id,status) SELECT id,runtime_id,$2,'completed' FROM agent WHERE id=$1 RETURNING id`, w.bot["N"], w.chat("O"))
	w.expect(t, "GET", "/api/tasks/"+task+"/usage", nil,
		requesterCase{"O", "O", 200}, requesterCase{"O", "M", 403}, requesterCase{"M", "O", 403}, requesterCase{"O", "", 403})
}

// restartIssue has a bot create an issue for requester, assigned to bot N, and
// ages it so that nothing but a sweep will start it again.
func (w *taskTokenWorld) restartIssue(requester string) string {
	w.t.Helper()
	token := w.botToken("M", "O", requester)
	id := w.create(token, map[string]any{"title": "restart for " + requester, "status": "todo", "assignee_type": "agent", "assignee_id": w.bot["N"]})
	w.exec(`DELETE FROM agent_task_queue WHERE issue_id=$1`, id)
	w.exec(`UPDATE agent SET status='idle' WHERE id=$1`, w.bot["N"])
	return id
}

// A run that starts by itself on an issue a bot created acts for the person the
// bot created it for, with no more access than they have.
func TestAutomaticRestartKeepsRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	restarts := map[string]func(w *taskTokenWorld, id string){
		"stale todo": func(w *taskTokenWorld, id string) {
			w.exec(`UPDATE issue SET updated_at=now()-interval '30 days' WHERE id=$1`, id)
			q, bus := db.New(testPool), events.New()
			service.NewIssueService(q, testPool, bus, nil, service.NewTaskService(q, testPool, nil, bus)).
				SweepStaleAssigned(context.Background(), util.MustParseUUID(w.ws))
		},
		"waiting recall": func(w *taskTokenWorld, id string) {
			w.exec(`UPDATE issue SET status='blocked', metadata=jsonb_build_object('waiting_on','agent:'||$2::text,'waiting_since',$3::text,'unblock_condition','x') WHERE id=$1`,
				id, w.bot["N"], nowMinusHoursRFC3339(100))
			q := db.New(testPool)
			sweepWaitingRecalls(context.Background(), q, service.NewTaskService(q, testPool, nil, events.New()))
		},
	}
	for name, restart := range restarts {
		for requester, want := range map[string]int{"G": denied, "M": okay, "O": okay, "": okay} {
			t.Run(name+"/requester="+requester, func(t *testing.T) {
				w := newTaskTokenWorld(t)
				w.general()
				other, id := w.issue("O"), w.restartIssue(requester)
				restart(w, id)
				if got := w.scan(`SELECT count(*)::text FROM agent_task_queue WHERE issue_id=$1`, id); got != "1" {
					t.Fatalf("started %s runs, want 1", got)
				}
				if got := w.who(w.scan(`SELECT initiator_user_id FROM agent_task_queue WHERE issue_id=$1`, id)); got != requester {
					t.Errorf("run acts for %q, want %q", got, requester)
				}
				token := w.token(w.scan(`SELECT id FROM agent_task_queue WHERE issue_id=$1`, id), "O")
				if code, body := w.call(token, "GET", "/api/issues/"+id, nil); code != okay {
					t.Errorf("own issue: %d: %s", code, body)
				}
				if code, body := w.call(token, "GET", "/api/issues/"+other, nil); code != want {
					t.Errorf("other issue: %d, want %d: %s", code, want, body)
				}
			})
		}
	}
}

// Issues an autopilot opens keep the person its runs act for.
func TestAutopilotIssueKeepsRequester(t *testing.T) {
	t.Setenv(taskTokenAuditEnv, "")
	w := newTaskTokenWorld(t)
	id := w.autopilot("member", w.user["M"])
	w.exec(`UPDATE autopilot SET execution_mode='create_issue' WHERE id=$1`, id)
	if code, body := w.call(w.pat["O"], "POST", "/api/autopilots/"+id+"/trigger", map[string]any{}); code != okay {
		t.Fatalf("trigger: %d: %s", code, body)
	}
	if got := w.who(w.scan(`SELECT user_id FROM issue_requester WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)`, w.ws)); got != "O" {
		t.Errorf("requester %q, want O", got)
	}
}
