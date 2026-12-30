package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Runs the gate inside a real router: the route is not fully resolved when the
// middleware runs, so calling the allowlist with a full pattern is not enough.
func TestTaskTokenRouteGateInsideRouter(t *testing.T) {
	t.Setenv("MULTICA_TASK_TOKEN_AUDIT_ONLY", "")
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(TaskTokenRouteGate)
		r.Route("/api/agents", func(r chi.Router) {
			r.Route("/{id}", func(r chi.Router) {
				r.Put("/", ok)
				r.Put("/skills", ok)
			})
		})
		r.Route("/api/issues", func(r chi.Router) {
			r.Route("/{id}", func(r chi.Router) {
				r.Get("/comments", ok)
				r.Get("/subscribers", ok)
				r.Delete("/", ok)
			})
		})
		r.Route("/api/workspaces/{id}", func(r chi.Router) {
			r.Get("/", ok)
			r.Get("/invitations", ok)
		})
	})

	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"PUT", "/api/agents/a1", 200},
		{"GET", "/api/issues/i1/comments", 200},
		{"GET", "/api/workspaces/w1/", 200},
		{"PUT", "/api/agents/a1/skills", 403},
		{"GET", "/api/issues/i1/subscribers", 403},
		{"DELETE", "/api/issues/i1", 403},
		{"DELETE", "/api/issues/i1%2Fmetadata%2Fk", 403},
		{"GET", "/api/workspaces/w1/invitations", 403},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("X-Actor-Source", "task_token")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, w.Code, c.want)
		}
	}
}
