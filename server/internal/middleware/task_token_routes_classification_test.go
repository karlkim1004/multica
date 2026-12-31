package middleware

import "testing"

// One row per CLI request that was reviewed before enforcement was enabled.
func TestTaskTokenReviewedCommandDecisions(t *testing.T) {
	allow := [][2]string{
		{"GET", "/api/tasks/t1/messages"}, {"POST", "/api/scheduling-tasks"},
		{"PATCH", "/api/autopilots/a1/triggers/r1"},
		{"PUT", "/api/comments/c1"}, {"POST", "/api/comments/c1/resolve"}, {"DELETE", "/api/comments/c1/resolve"},
		{"POST", "/api/issues/i1/squad-evaluated"}, {"GET", "/api/issues/i1/subscribers"},
		{"POST", "/api/issues/i1/labels"}, {"DELETE", "/api/issues/i1/labels/l1"}, {"GET", "/api/labels/l1"},
		{"GET", "/api/tasks/t1/usage"}, {"GET", "/api/runtimes/r1/usage"}, {"GET", "/api/runtimes/r1/activity"},
		{"GET", "/api/workspaces/w1/runtime-profiles"}, {"POST", "/api/agents"}, {"PUT", "/api/projects/p1"},
	}
	deny := [][2]string{
		{"DELETE", "/api/autopilots/a1"}, {"DELETE", "/api/autopilots/a1/triggers/r1"},
		{"POST", "/api/autopilots/a1/triggers/r1/rotate-webhook-token"}, {"POST", "/api/autopilots/a1/runs/n1/retry-delivery"},
		{"POST", "/api/issues/i1/unsubscribe"},
		{"POST", "/api/agents/from-template"}, {"POST", "/api/agents/a1/archive"}, {"POST", "/api/agents/a1/restore"},
		{"GET", "/api/agents/a1/env"}, {"PUT", "/api/agents/a1/env"}, {"POST", "/api/agents/a1/aido-owner-binding"},
		{"PUT", "/api/agents/a1/skills"}, {"POST", "/api/agents/a1/skills/add"},
		{"POST", "/api/chat/sessions/s1/messages"},
		{"POST", "/api/labels"}, {"PUT", "/api/labels/l1"}, {"DELETE", "/api/labels/l1"},
		{"DELETE", "/api/projects/p1"}, {"POST", "/api/projects/p1/resources"},
		{"PUT", "/api/projects/p1/resources/x"}, {"DELETE", "/api/projects/p1/resources/x"},
		{"POST", "/api/skills"}, {"PUT", "/api/skills/s1"}, {"DELETE", "/api/skills/s1"}, {"POST", "/api/skills/import"},
		{"PUT", "/api/skills/s1/files"}, {"DELETE", "/api/skills/s1/files/f1"},
		{"POST", "/api/squads"}, {"PUT", "/api/squads/s1"}, {"DELETE", "/api/squads/s1"},
		{"POST", "/api/squads/s1/members"}, {"DELETE", "/api/squads/s1/members"}, {"PATCH", "/api/squads/s1/members/role"},
		{"DELETE", "/api/runtimes/r1"},
		{"GET", "/api/runtimes/r1/usage/by-agent"}, {"GET", "/api/runtimes/r1/usage/by-hour"},
		{"GET", "/api/workspaces/w1/runtime-profiles/p1"},
		{"POST", "/api/runtimes/r1/update"}, {"GET", "/api/runtimes/r1/update/u1"},
		{"POST", "/api/runtimes/r1/archive-agents-and-delete"},
		{"POST", "/api/workspaces/w1/runtime-profiles"},
		{"PATCH", "/api/workspaces/w1"}, {"PATCH", "/api/me"},
		{"GET", "/api/tokens"}, {"POST", "/api/tokens"}, {"DELETE", "/api/tokens/k1"},
	}
	for want, rows := range map[bool][][2]string{true: allow, false: deny} {
		for _, row := range rows {
			if got := TaskTokenRouteAllowed(row[0], row[1]); got != want {
				t.Errorf("%s %s allowed=%v, want %v", row[0], row[1], got, want)
			}
		}
	}
}
