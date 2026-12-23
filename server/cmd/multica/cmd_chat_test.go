package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/spf13/cobra"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestChatReadUsesRegisteredRoutes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		path string
	}{
		{"list", nil, "/api/chat/sessions"},
		{"get", []string{"session"}, "/api/chat/sessions/session"},
		{"messages", []string{"session"}, "/api/chat/sessions/session/messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.Method != "GET" || r.URL.Path != tc.path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			t.Setenv("MULTICA_SERVER_URL", srv.URL)
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-test")
			t.Setenv("MULTICA_TOKEN", "mat_fixture")
			cmd := &cobra.Command{Use: tc.name}
			if err := runChatRead(cmd, tc.args); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("no read request")
			}
		})
	}
}

func TestChatSend(t *testing.T) {
	const session = "cbe825b2-a63f-44ab-8af3-0ad1e01e0040"
	const content = "시험 메시지\n`$HOME`\n"
	const response = `{"message_id":"fixture-message","task_id":"fixture-task","attachment_ids":null,"created_at":"2026-12-05T00:00:00Z"}`
	for _, tc := range []struct {
		name    string
		content string
		status  int
		exit    int
	}{
		{"success", content, 201, 0},
		{"blank", " \n\t", 0, cli.ExitGeneric},
		{"not-found", content, 404, cli.ExitNotFound},
		{"forbidden", content, 403, cli.ExitAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.URL.Path != "/api/chat/sessions/"+session+"/messages" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer mat_fixture" || r.Header.Get("X-Workspace-ID") != "ws-test" {
					t.Error("missing fixture authentication/workspace")
				}
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["content"] != tc.content || len(body) != 1 {
					t.Errorf("unexpected body: %v, %v", body, err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status == 201 {
					fmt.Fprint(w, response)
				} else {
					fmt.Fprint(w, `{"error":"fixture rejection"}`)
				}
			}))
			defer srv.Close()
			t.Setenv("MULTICA_SERVER_URL", srv.URL)
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-test")
			t.Setenv("MULTICA_TOKEN", "mat_fixture")
			contentFile := filepath.Join(t.TempDir(), "message.txt")
			if err := os.WriteFile(contentFile, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd := newChatSendCommand()
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{session, "--content-file", contentFile, "--output", "json"})
			err := cmd.Execute()
			if got := cli.ExitCodeFor(err); got != tc.exit {
				t.Fatalf("exit = %d, want %d: %v", got, tc.exit, err)
			}
			wantCalls := int32(1)
			if tc.status == 0 {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("calls = %d, want %d", calls.Load(), wantCalls)
			}
			if tc.exit != 0 {
				if out.Len() != 0 {
					t.Fatalf("unexpected stdout: %s", out.String())
				}
				return
			}
			var got, want any
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(response), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("response = %v, want %v", got, want)
			}
			t.Logf("fixture session %s send count=1 raw=%s", session, out.String())
		})
	}
}

func TestChatCreate(t *testing.T) {
	const agentID = "cbe825b2-a63f-44ab-8af3-0ad1e01e0040"
	const response = `{"id":"fixture-session","agent_id":"cbe825b2-a63f-44ab-8af3-0ad1e01e0040","title":"Synthetic QA"}`
	for _, tc := range []struct {
		name, agent, output string
		status, exit        int
	}{
		{"created", agentID, "json", 201, 0},
		{"unauthenticated", agentID, "json", 401, cli.ExitAuth},
		{"forbidden", agentID, "json", 403, cli.ExitAuth},
		{"missing-agent", "", "json", 0, cli.ExitGeneric},
		{"invalid-agent", "not-a-uuid", "json", 0, cli.ExitGeneric},
		{"bad-output", agentID, "table", 0, cli.ExitGeneric},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/api/chat/sessions" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer mat_fixture" || r.Header.Get("X-Workspace-ID") != "ws-test" {
					t.Error("missing fixture authentication/workspace")
				}
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["agent_id"] != agentID || body["title"] != "Synthetic QA" || len(body) != 2 {
					t.Errorf("unexpected body: %v, %v", body, err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status == 201 {
					fmt.Fprint(w, response)
				} else {
					fmt.Fprint(w, `{"error":"fixture rejection"}`)
				}
			}))
			defer srv.Close()
			t.Setenv("MULTICA_SERVER_URL", srv.URL)
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-test")
			t.Setenv("MULTICA_TOKEN", "mat_fixture")
			var out bytes.Buffer
			cmd := newChatCreateCommand()
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--agent-id", tc.agent, "--title", "Synthetic QA", "--output", tc.output})
			err := cmd.Execute()
			if got := cli.ExitCodeFor(err); got != tc.exit {
				t.Fatalf("exit = %d, want %d: %v", got, tc.exit, err)
			}
			wantCalls := int32(1)
			if tc.status == 0 {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("calls = %d, want %d", calls.Load(), wantCalls)
			}
			if tc.exit != 0 {
				if out.Len() != 0 {
					t.Fatalf("unexpected stdout: %q", out.String())
				}
				return
			}
			var got, want any
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(response), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("response = %v, want %v", got, want)
			}
		})
	}
}
