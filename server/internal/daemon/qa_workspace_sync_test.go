package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
)

func TestQAWorkspaceSyncUsesOnlyApprovedWorkspaceAndRuntime(t *testing.T) {
	const workspaceID = "4f5aea5a-329e-402f-90a5-152e1fac78ff"
	const runtimeID = "bdb69366-07bd-4dc3-94b2-f61ca89ed123"
	for _, tc := range []struct {
		name, profile, configuredRuntime, responseWorkspace string
		wantRequest, wantRuntime                            bool
	}{
		{"scoped", "nex1979-qa", runtimeID, workspaceID, true, true},
		{"foreign response", "nex1979-qa", runtimeID, "other", true, false},
		{"missing runtime", "nex1979-qa", "", workspaceID, false, false},
		{"wrong profile", "other", runtimeID, workspaceID, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, r.Method+" "+r.URL.Path)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{WorkspaceID: tc.responseWorkspace})
			}))
			defer server.Close()
			d := New(Config{
				Profile: tc.profile,
				QATurnCapture: &QATurnCaptureConfig{
					WorkspaceID: workspaceID, RuntimeID: tc.configuredRuntime,
				},
			}, slog.Default())
			d.client = NewClient(server.URL)

			if err := d.syncWorkspacesFromAPI(context.Background()); (err == nil) != tc.wantRuntime {
				t.Fatalf("sync result: %v", err)
			}
			if tc.wantRuntime {
				if ids := d.allRuntimeIDs(); !reflect.DeepEqual(ids, []string{runtimeID}) || !d.qaAllowsPoller(runtimeID) {
					t.Fatalf("runtime selection: %v", ids)
				}
				if err := d.reregisterWorkspaceAfterRuntimeGone(context.Background(), workspaceID); err == nil {
					t.Fatal("QA runtime registration did not fail closed")
				}
				if _, removed := d.removeStaleRuntime(runtimeID); !removed {
					t.Fatal("runtime was not tracked")
				}
				if err := d.syncWorkspacesFromAPI(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if ids := d.allRuntimeIDs(); len(ids) != 0 {
				t.Fatalf("unexpected tracked runtimes: %v", ids)
			}
			var want []string
			if tc.wantRequest {
				want = append(want, "GET /api/daemon/workspaces/"+workspaceID+"/repos")
			}
			if tc.wantRuntime {
				want = append(want, want[0])
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(requests, want) {
				t.Fatalf("requests: got %v, want %v", requests, want)
			}
		})
	}
}
