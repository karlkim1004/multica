package main

import (
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func TestTaskTokenPolicyClassifiesEveryRouterRoute(t *testing.T) {
	router := NewRouter(nil, nil, nil, analytics.NoopClient{}, nil)
	count := 0
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		count++
		if !middleware.TaskTokenRouteClassified(method, route) {
			t.Errorf("unclassified router route: %s %s", method, route)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk router: %v", err)
	}
	if count == 0 {
		t.Fatal("router walk found no routes")
	}
}
