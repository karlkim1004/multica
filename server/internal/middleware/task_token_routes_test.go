package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTaskTokenRouteAllowlist(t *testing.T) {
	for _, tc := range []struct {
		method, route string
		allow         bool
	}{
		{"GET", "/api/issues/{id}/", true},
		{"POST", "/api/issues/{id}/comments", true},
		{"GET", "/api/attachments/{id}/download", true},
		{"GET", "/api/agents/{id}/", true},
		{"PUT", "/api/agents/{id}", true},
		{"POST", "/api/issues/11111111-1111-4111-8111-111111111111/comments", true},
		{"POST", "/api/issues/11111111-1111-4111-8111-111111111111/comments/extra", false},
		{"POST", "/api/workspaces/", false},
		{"DELETE", "/api/workspaces/{id}/", false},
		{"POST", "/api/workspaces/{id}/leave", false},
		{"DELETE", "/api/workspaces/{id}/members/{memberId}", false},
		{"POST", "/api/workspaces/{id}/members", false},
		{"DELETE", "/api/workspaces/{id}/invitations/{invitationId}", false},
		{"GET", "/api/invitations/", false},
		{"GET", "/api/inbox/", false},
		{"POST", "/api/inbox/{id}/read", false},
		{"PUT", "/api/notification-preferences/", false},
		{"PATCH", "/api/me/", false},
		{"POST", "/api/tokens/", false},
		{"DELETE", "/api/tokens/{id}", false},
		{"POST", "/api/cli-token", false},
		{"PATCH", "/api/agents/{id}/", false},
		{"DELETE", "/api/runtimes/{runtimeId}/", false},
		{"POST", "/api/agents/from-template", false},
	} {
		if got := TaskTokenRouteAllowed(tc.method, tc.route); got != tc.allow {
			t.Errorf("TaskTokenRouteAllowed(%q,%q)=%v, want %v", tc.method, tc.route, got, tc.allow)
		}
	}
}

func TestTaskTokenRouteInventoryRejectsUnknownAPIFamily(t *testing.T) {
	if TaskTokenRouteClassified("DELETE", "/api/zz-unclassified-probe") {
		t.Fatal("unknown API route was treated as reviewed; route scan would miss a new surface")
	}
	if !TaskTokenRouteClassified("DELETE", "/api/workspaces/{id}/") {
		t.Fatal("known, default-denied workspace route must remain classified")
	}
	for _, route := range []string{"/api/issues/zz-probe/purge-all", "/api/tokens-zz-probe", "/api/issues/{id}/purge-all"} {
		if TaskTokenRouteClassified("DELETE", route) {
			t.Errorf("unregistered route %s was classified", route)
		}
	}
}

func TestTaskTokenRouteGateAuditOnlyPreservesHandlerResponse(t *testing.T) {
	t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", "true")
	called := false
	h := TaskTokenRouteGate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodPost, "/api/workspaces/", nil)
	r.Header.Set("X-Actor-Source", "task_token")
	r.Header.Set("X-Task-ID", "task-fixture")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !called || w.Code != http.StatusNoContent {
		t.Fatalf("audit-only changed response or skipped handler: called=%v status=%d", called, w.Code)
	}
}

func TestTaskTokenRouteGateDeniesUnknownRoute(t *testing.T) {
	t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", "false")
	h := TaskTokenRouteGate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodPatch, "/api/new-sensitive-route", nil)
	r.Header.Set("X-Actor-Source", "task_token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unlisted route status=%d, want 403", w.Code)
	}
}
