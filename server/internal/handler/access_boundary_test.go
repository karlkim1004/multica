package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
)

func TestListAgentSkills_PrivateAgentForbidsPlainMember(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	agentID, ownerID, memberID := privateAgentTestFixture(t)
	for user, want := range map[string]int{testUserID: http.StatusOK, ownerID: http.StatusOK, memberID: http.StatusForbidden} {
		w := httptest.NewRecorder()
		testHandler.ListAgentSkills(w, withURLParam(newRequestAs(user, "GET", "/api/agents/"+agentID+"/skills", nil), "id", agentID))
		if w.Code != want {
			t.Errorf("ListAgentSkills as %s: got %d, want %d: %s", user, w.Code, want, w.Body.String())
		}
	}
}

func TestWebhookCredentialOnlyForManagers(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	agentID, _, memberID := privateAgentTestFixture(t)
	ctx := context.Background()
	var apID, triggerID string
	// A public agent, so that a plain member may edit the autopilot at all.
	if _, err := testPool.Exec(ctx, `UPDATE agent SET visibility = 'workspace' WHERE id = $1`, agentID); err != nil {
		t.Fatalf("publish agent: %v", err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO autopilot (workspace_id, title, assignee_type, assignee_id, execution_mode, created_by_type, created_by_id)
		VALUES ($1, 'webhook-credential', 'agent', $2, 'create_issue', 'member', $3) RETURNING id
	`, testWorkspaceID, agentID, testUserID).Scan(&apID); err != nil {
		t.Fatalf("create autopilot: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, apID) })
	const credential = "awt_access_boundary_test_credential"
	if err := testPool.QueryRow(ctx, `
		INSERT INTO autopilot_trigger (autopilot_id, kind, webhook_token) VALUES ($1, 'webhook', $2) RETURNING id
	`, apID, credential).Scan(&triggerID); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	request := func(user, method string, body any) *http.Request {
		return withURLParams(newRequestAs(user, method, "/api/autopilots/"+apID, body), "id", apID, "triggerId", triggerID)
	}

	for user, visible := range map[string]bool{testUserID: true, memberID: false} {
		w := httptest.NewRecorder()
		testHandler.GetAutopilot(w, request(user, "GET", nil))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), credential) != visible {
			t.Errorf("GetAutopilot as %s: code %d, credential visible want %v", user, w.Code, visible)
		}
		w = httptest.NewRecorder()
		testHandler.UpdateAutopilotTrigger(w, request(user, "PATCH", map[string]any{"enabled": true}))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), credential) != visible {
			t.Errorf("UpdateAutopilotTrigger as %s: code %d, credential visible want %v", user, w.Code, visible)
		}
	}

	for name, call := range map[string]func(*httptest.ResponseRecorder){
		"create": func(w *httptest.ResponseRecorder) {
			testHandler.CreateAutopilotTrigger(w, request(memberID, "POST", map[string]any{"kind": "webhook"}))
		},
		"rotate": func(w *httptest.ResponseRecorder) {
			testHandler.RotateAutopilotTriggerWebhookToken(w, request(memberID, "POST", nil))
		},
		"signing-secret": func(w *httptest.ResponseRecorder) {
			testHandler.SetAutopilotTriggerSigningSecret(w, request(memberID, "PUT", map[string]any{"signing_secret": strings.Repeat("x", 32)}))
		},
	} {
		w := httptest.NewRecorder()
		call(w)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s as plain member: got %d, want 403: %s", name, w.Code, w.Body.String())
		}
	}
}

func TestInitiateListModels_PrivateRuntimeForbidsPlainMember(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	_, _, memberID := privateAgentTestFixture(t)
	runtimeID := handlerTestRuntimeID(t)
	w := httptest.NewRecorder()
	testHandler.InitiateListModels(w, withURLParam(newRequestAs(memberID, "POST", "/api/runtimes/"+runtimeID+"/models", nil), "runtimeId", runtimeID))
	if w.Code != http.StatusForbidden {
		t.Errorf("got %d, want 403: %s", w.Code, w.Body.String())
	}
}

// Reading a model list result needs the same access as requesting it, and the
// request must belong to the runtime in the URL.
func TestGetModelListRequest_RequiresRuntimeAccess(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	_, _, memberID := privateAgentTestFixture(t)
	runtimeID := handlerTestRuntimeID(t)
	otherRuntimeID := createRuntimeLocalSkillTestRuntime(t, memberID)
	req, err := testHandler.ModelListStore.Create(context.Background(), runtimeID)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var outsiderID string
	if err := testPool.QueryRow(context.Background(),
		`INSERT INTO "user" (name, email) VALUES ('Model List Outsider', 'model-list-outsider@multica.ai') RETURNING id`).Scan(&outsiderID); err != nil {
		t.Fatalf("create outsider: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, outsiderID) })

	for _, tc := range []struct {
		name, userID, runtimeID string
		want                    int
	}{
		{"workspace owner", testUserID, runtimeID, http.StatusOK},
		{"plain member", memberID, runtimeID, http.StatusForbidden},
		{"plain member through own runtime", memberID, otherRuntimeID, http.StatusNotFound},
		{"non-member", outsiderID, runtimeID, http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		r := newRequestAs(tc.userID, "GET", "/api/runtimes/"+tc.runtimeID+"/models/"+req.ID, nil)
		testHandler.GetModelListRequest(w, withURLParams(r, "runtimeId", tc.runtimeID, "requestId", req.ID))
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d: %s", tc.name, w.Code, tc.want, w.Body.String())
		}
	}
}

// Editing or starting an autopilot decides what its agent is told, so for a
// private agent it needs the same standing as handing that agent work.
func TestAutopilotPrivateAgentNeedsAgentAccess(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	agentID, ownerID, memberID := privateAgentTestFixture(t)
	ctx := context.Background()
	var apID, triggerID, deliveryID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO autopilot (workspace_id, title, assignee_type, assignee_id, execution_mode, created_by_type, created_by_id)
		VALUES ($1, 'private-agent-access', 'agent', $2, 'run_only', 'member', $3) RETURNING id
	`, testWorkspaceID, agentID, testUserID).Scan(&apID); err != nil {
		t.Fatalf("create autopilot: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM webhook_delivery WHERE autopilot_id = $1`, apID)
		testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE title = 'private-agent-access'`)
	})
	if err := testPool.QueryRow(ctx, `
		INSERT INTO autopilot_trigger (autopilot_id, kind, cron_expression, timezone) VALUES ($1, 'schedule', '0 3 * * *', 'UTC') RETURNING id
	`, apID).Scan(&triggerID); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO webhook_delivery (workspace_id, autopilot_id, trigger_id, provider, signature_status, status, raw_body)
		VALUES ($1, $2, $3, 'generic', 'not_required', 'dispatched', '{"a":1}') RETURNING id
	`, testWorkspaceID, apID, triggerID).Scan(&deliveryID); err != nil {
		t.Fatalf("create delivery: %v", err)
	}

	calls := []struct {
		name    string
		method  string
		body    any
		handler http.HandlerFunc
	}{
		{"create", "POST", map[string]any{"title": "private-agent-access", "assignee_id": agentID, "execution_mode": "run_only"}, testHandler.CreateAutopilot},
		{"update", "PATCH", map[string]any{"description": "changed"}, testHandler.UpdateAutopilot},
		{"create trigger", "POST", map[string]any{"kind": "schedule", "cron_expression": "0 4 * * *"}, testHandler.CreateAutopilotTrigger},
		{"update trigger", "PATCH", map[string]any{"enabled": true}, testHandler.UpdateAutopilotTrigger},
		{"run", "POST", nil, testHandler.TriggerAutopilot},
		{"replay", "POST", nil, testHandler.ReplayAutopilotDelivery},
	}
	request := func(user, method string, body any) *http.Request {
		return withURLParams(newRequestAs(user, method, "/api/autopilots/"+apID, body),
			"id", apID, "triggerId", triggerID, "deliveryId", deliveryID)
	}
	for _, c := range calls {
		// The plain member, on their own and through a bot working for them.
		bot := request(testUserID, c.method, c.body)
		bot = bot.WithContext(middleware.WithTaskTokenScope(bot.Context(), middleware.TaskTokenScope{
			CredentialUserID: testUserID, InitiatorUserID: memberID,
		}))
		for who, req := range map[string]*http.Request{"member": request(memberID, c.method, c.body), "bot for member": bot} {
			w := httptest.NewRecorder()
			c.handler(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s as %s: got %d, want 403: %s", c.name, who, w.Code, w.Body.String())
			}
		}
		for who, user := range map[string]string{"agent owner": ownerID, "workspace owner": testUserID} {
			w := httptest.NewRecorder()
			c.handler(w, request(user, c.method, c.body))
			if w.Code >= 300 {
				t.Errorf("%s as %s: got %d: %s", c.name, who, w.Code, w.Body.String())
			}
		}
	}

	// A public agent's autopilot stays editable by any member.
	if _, err := testPool.Exec(ctx, `UPDATE agent SET visibility = 'workspace' WHERE id = $1`, agentID); err != nil {
		t.Fatalf("publish agent: %v", err)
	}
	w := httptest.NewRecorder()
	testHandler.UpdateAutopilot(w, request(memberID, "PATCH", map[string]any{"description": "changed"}))
	if w.Code != http.StatusOK {
		t.Errorf("public agent autopilot update as member: got %d: %s", w.Code, w.Body.String())
	}
}
