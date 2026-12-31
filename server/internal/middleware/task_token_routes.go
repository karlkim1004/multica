package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
)

// TaskTokenRouteAllowed is the single method/route allowlist for agent task
// credentials. Route patterns are chi's registered patterns, not client input.
// Any route absent from this list is denied.
func TaskTokenRouteAllowed(method, route string) bool {
	for _, rule := range taskTokenAllowedRoutes {
		if method == rule.method && (route == rule.route || taskTokenPathMatches(rule.route, route)) {
			return true
		}
	}
	return false
}

func taskTokenPathMatches(template, path string) bool {
	for ti, pi := 0, 0; ; {
		if ti == len(template) || pi == len(path) {
			return ti == len(template) && pi == len(path)
		}
		if template[ti] == '{' {
			end := strings.IndexByte(template[ti:], '}')
			if end < 0 {
				return false
			}
			end += ti
			if end == ti+1 {
				return false
			}
			segmentEnd := strings.IndexByte(path[pi:], '/')
			if segmentEnd < 0 {
				segmentEnd = len(path) - pi

			}
			if segmentEnd == 0 {
				return false
			}
			ti = end + 1
			pi += segmentEnd
			continue
		}
		if template[ti] != path[pi] {
			return false
		}
		ti++
		pi++
	}
}

// TaskTokenRouteClassified reports whether a registered method/pattern is in
// the task-token allowlist or the exact reviewed router inventory. New routes
// must be reviewed explicitly; matching an existing URL prefix is insufficient.
func TaskTokenRouteClassified(method, route string) bool {
	if TaskTokenRouteAllowed(method, route) {
		return true
	}
	_, reviewed := taskTokenReviewedRoutes[taskTokenRouteRule{method: method, route: route}]
	return reviewed
}

type taskTokenRouteRule struct{ method, route string }

var taskTokenAllowedRoutes = []taskTokenRouteRule{
	{"GET", "/api/issues/"}, {"GET", "/api/issues"}, {"GET", "/api/issues/search"},
	{"GET", "/api/issues/child-progress"}, {"GET", "/api/issues/children"}, {"GET", "/api/issues/grouped"},
	{"POST", "/api/issues"}, {"POST", "/api/issues/"},
	{"GET", "/api/issues/{id}"}, {"GET", "/api/issues/{id}/"}, {"PUT", "/api/issues/{id}"}, {"PUT", "/api/issues/{id}/"},
	{"GET", "/api/issues/{id}/comments"}, {"POST", "/api/issues/{id}/comments"},
	{"GET", "/api/issues/{id}/timeline"}, {"GET", "/api/issues/{id}/attachments"},
	{"GET", "/api/issues/{id}/children"}, {"GET", "/api/issues/{id}/labels"},
	{"GET", "/api/issues/{id}/metadata"}, {"PUT", "/api/issues/{id}/metadata/{key}"},
	{"DELETE", "/api/issues/{id}/metadata/{key}"}, {"GET", "/api/issues/{id}/pull-requests"},
	{"GET", "/api/issues/{id}/task-runs"}, {"GET", "/api/issues/{id}/usage"},
	{"POST", "/api/issues/{id}/rerun"}, {"POST", "/api/issues/{id}/subscribe"}, {"POST", "/api/tasks/{taskId}/cancel"},
	{"GET", "/api/attachments/{id}"}, {"GET", "/api/attachments/{id}/download"},
	{"GET", "/api/attachments/{id}/content"}, {"POST", "/api/upload-file"},
	{"GET", "/api/agents"}, {"GET", "/api/agents/"}, {"GET", "/api/agents/{id}"}, {"GET", "/api/agents/{id}/"},
	{"PUT", "/api/agents/{id}"}, {"PUT", "/api/agents/{id}/"},
	{"GET", "/api/agents/{id}/skills"}, {"GET", "/api/agents/{id}/tasks"}, {"GET", "/api/me"},
	{"GET", "/api/workspaces"}, {"GET", "/api/workspaces/"}, {"GET", "/api/workspaces/{id}"},
	{"GET", "/api/workspaces/{id}/"}, {"GET", "/api/workspaces/{id}/members"},
	{"GET", "/api/labels"}, {"GET", "/api/labels/"}, {"GET", "/api/runtimes"}, {"GET", "/api/runtimes/"},
	{"DELETE", "/api/comments/{commentId}"}, {"DELETE", "/api/comments/{commentId}/"},
	{"GET", "/api/squads"}, {"GET", "/api/squads/"}, {"GET", "/api/squads/{id}"}, {"GET", "/api/squads/{id}/"}, {"GET", "/api/squads/{id}/members"},
	{"GET", "/api/autopilots"}, {"GET", "/api/autopilots/"}, {"GET", "/api/autopilots/{id}"}, {"GET", "/api/autopilots/{id}/"},
	{"POST", "/api/autopilots"}, {"POST", "/api/autopilots/"},
	{"PATCH", "/api/autopilots/{id}"}, {"PATCH", "/api/autopilots/{id}/"},
	{"POST", "/api/autopilots/{id}/triggers"},
	{"GET", "/api/autopilots/{id}/runs"}, {"GET", "/api/autopilots/{id}/runs/{runId}"},
	{"POST", "/api/autopilots/{id}/trigger"},
	{"GET", "/api/chat/sessions"}, {"GET", "/api/chat/sessions/"}, {"GET", "/api/chat/sessions/{sessionId}"}, {"GET", "/api/chat/sessions/{sessionId}/"},
	{"GET", "/api/chat/sessions/{sessionId}/messages"}, {"GET", "/api/chat/sessions/{sessionId}/messages/page"},
	{"GET", "/api/skills"}, {"GET", "/api/skills/"}, {"GET", "/api/skills/search"}, {"GET", "/api/skills/{id}"}, {"GET", "/api/skills/{id}/"},
	{"GET", "/api/skills/{id}/files"}, {"GET", "/api/projects"}, {"GET", "/api/projects/"},
	{"GET", "/api/projects/{id}"}, {"GET", "/api/projects/{id}/"}, {"GET", "/api/projects/{id}/resources"}, {"POST", "/api/projects"}, {"POST", "/api/projects/"},
	// Everyday agent work. Each handler applies its own membership, private
	// agent and ownership checks on top of this list.
	{"GET", "/api/tasks/{taskId}/messages"}, {"POST", "/api/scheduling-tasks"},
	{"PATCH", "/api/autopilots/{id}/triggers/{triggerId}"},
	{"PUT", "/api/comments/{commentId}"}, {"PUT", "/api/comments/{commentId}/"},
	{"POST", "/api/comments/{commentId}/resolve"}, {"DELETE", "/api/comments/{commentId}/resolve"},
	{"POST", "/api/issues/{id}/squad-evaluated"}, {"GET", "/api/issues/{id}/subscribers"},
	{"POST", "/api/issues/{id}/labels"}, {"DELETE", "/api/issues/{id}/labels/{labelId}"},
	{"GET", "/api/labels/{id}"}, {"GET", "/api/labels/{id}/"},
	// Judged by the person who asked for the task; see requireTaskTokenPeople.
	{"GET", "/api/tasks/{taskId}/usage"},
	{"GET", "/api/runtimes/{runtimeId}/usage"}, {"GET", "/api/runtimes/{runtimeId}/activity"},
	{"GET", "/api/workspaces/{id}/runtime-profiles"},
	{"POST", "/api/agents"}, {"POST", "/api/agents/"},
	{"PUT", "/api/projects/{id}"}, {"PUT", "/api/projects/{id}/"},
}

// routedPath is the path chi routes on.
func routedPath(r *http.Request) string {
	if r.URL.RawPath != "" {
		return r.URL.RawPath
	}
	return r.URL.Path
}

// TaskTokenRouteGate enforces the allowlist for mat_ credentials after Auth
// has stamped the actor. Audit-only mode observes newly denied requests while
// preserving their pre-gate response. It never logs credentials or bodies.
func TaskTokenRouteGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Actor-Source") != "task_token" {
			next.ServeHTTP(w, r)
			return
		}
		// Match the concrete path only. This middleware runs before routing
		// finishes, so chi's route pattern still ends in a wildcard that would
		// satisfy any "{param}" rule.
		if TaskTokenRouteAllowed(r.Method, routedPath(r)) {
			next.ServeHTTP(w, r)
			return
		}
		if TaskTokenAuditOnly(r.Context()) {
			slog.Warn("task token route would be denied", "method", r.Method, "route", routedPath(r), "task_id", r.Header.Get("X-Task-ID"))
			next.ServeHTTP(w, r)
			return
		}
		slog.Warn("task token route denied", "method", r.Method, "route", routedPath(r), "task_id", r.Header.Get("X-Task-ID"))
		http.Error(w, `{"error":"task token route is not allowed"}`, http.StatusForbidden)
	})
}

func taskTokenAuditOnly() bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv("MULTICA_TASK_TOKEN_AUDIT_ONLY")))
	return value == "1" || value == "true" || value == "yes"
}

// TaskTokenAuditOnly reports whether authorization would-deny checks for this
// request should preserve their pre-policy response while recording only
// non-content facts. The grace period covers automation running for the token
// owner: a task known to act for someone else is always enforced.
func TaskTokenAuditOnly(ctx context.Context) bool {
	scope, _ := TaskTokenScopeFromContext(ctx)
	return taskTokenAuditOnly() && !scope.ActsForAnother()
}
