package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var (
	testServer      *httptest.Server
	testPool        *pgxpool.Pool
	testToken       string
	testUserID      string
	testWorkspaceID string
	testHub         *realtime.Hub
)

// jwtSecret is resolved at runtime via auth.JWTSecret() so it respects
// the JWT_SECRET env var (set in .env) and stays in sync with the server.

const (
	integrationTestEmail         = "integration-test@multica.ai"
	integrationTestName          = "Integration Tester"
	integrationTestWorkspaceSlug = "integration-tests"
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://multica:multica@localhost:5432/multica?sslmode=disable"
	}

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		fmt.Printf("Skipping integration tests: could not connect to database: %v\n", err)
		os.Exit(0)
	}
	if err := pool.Ping(ctx); err != nil {
		fmt.Printf("Skipping integration tests: database not reachable: %v\n", err)
		pool.Close()
		os.Exit(0)
	}

	testPool = pool
	testUserID, testWorkspaceID, err = setupIntegrationTestFixture(ctx, pool)
	if err != nil {
		fmt.Printf("Failed to set up integration test fixture: %v\n", err)
		pool.Close()
		os.Exit(1)
	}

	hub := realtime.NewHub()
	testHub = hub
	go hub.Run()

	bus := events.New()
	registerListeners(bus, hub, db.New(pool))
	router := NewRouter(pool, hub, bus, analytics.NoopClient{}, nil)
	testServer = httptest.NewServer(router)

	// Generate a JWT token directly for the test user
	testToken, err = generateTestJWT(testUserID, integrationTestEmail, integrationTestName)
	if err != nil {
		fmt.Printf("Failed to generate test JWT: %v\n", err)
		testServer.Close()
		pool.Close()
		os.Exit(1)
	}

	code := m.Run()

	if err := cleanupIntegrationTestFixture(context.Background(), pool); err != nil {
		fmt.Printf("Failed to clean up integration test fixture: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	testServer.Close()
	pool.Close()
	os.Exit(code)
}

func TestLogoutRevokesCookieAndBearerJWTsAndClosesWebSockets(t *testing.T) {
	for _, useBearer := range []bool{false, true} {
		label := "cookie"
		if useBearer {
			label = "bearer"
		}
		t.Run(label, func(t *testing.T) {
			token, err := generateTestJWT(testUserID, integrationTestEmail, integrationTestName)
			if err != nil {
				t.Fatal(err)
			}
			otherToken, err := generateTestJWT(testUserID, integrationTestEmail, integrationTestName)
			if err != nil {
				t.Fatal(err)
			}
			waitForNoHubConnections(t)
			wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws?workspace_id=" + testWorkspaceID
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Cookie": {auth.AuthCookieName + "=" + token}})
			if err != nil {
				t.Fatalf("websocket connect: %v", err)
			}
			defer conn.Close()
			defer resp.Body.Close()
			otherConn := connectRevocationWS(t, otherToken, testWorkspaceID)
			defer otherConn.Close()
			waitForHubConnections(t, 2)

			req, err := http.NewRequest(http.MethodPost, testServer.URL+"/auth/logout", nil)
			if err != nil {
				t.Fatal(err)
			}
			if useBearer {
				req.Header.Set("Authorization", "Bearer "+token)
			} else {
				req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: token})
			}
			started := time.Now()
			logoutResp, err := http.DefaultClient.Do(req)
			responseElapsed := time.Since(started)
			if err != nil {
				t.Fatalf("logout request: %v", err)
			}
			logoutResp.Body.Close()
			if logoutResp.StatusCode != http.StatusOK {
				t.Fatalf("logout status=%d, want 200", logoutResp.StatusCode)
			}

			_ = conn.SetReadDeadline(started.Add(2 * time.Second))
			_, _, err = conn.ReadMessage()
			closeElapsed := time.Since(started)
			if err == nil {
				t.Fatal("websocket remained open after logout")
			}
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatalf("read timed out instead of observing close: %v", err)
			}
			if closeElapsed > 2*time.Second {
				t.Fatalf("websocket close took %s", closeElapsed)
			}
			expectWebSocketStillOpen(t, otherConn)

			apiReq, _ := http.NewRequest(http.MethodGet, testServer.URL+"/api/me", nil)
			apiReq.Header.Set("Authorization", "Bearer "+token)
			apiResp, err := http.DefaultClient.Do(apiReq)
			if err != nil {
				t.Fatalf("request with logged-out JWT: %v", err)
			}
			apiResp.Body.Close()
			if apiResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("revoked bearer status=%d, want 401", apiResp.StatusCode)
			}
			otherReq, _ := http.NewRequest(http.MethodGet, testServer.URL+"/api/me", nil)
			otherReq.Header.Set("Authorization", "Bearer "+otherToken)
			otherResp, err := http.DefaultClient.Do(otherReq)
			if err != nil {
				t.Fatalf("request with other-device JWT: %v", err)
			}
			otherResp.Body.Close()
			if otherResp.StatusCode != http.StatusOK {
				t.Fatalf("other-device JWT status=%d, want 200", otherResp.StatusCode)
			}
			t.Logf("logout HTTP %d in %s; WebSocket closed in %s", logoutResp.StatusCode, responseElapsed, closeElapsed)
		})
	}
}

func TestLogoutRejectsInvalidTokenAndClearsCookie(t *testing.T) {
	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": testUserID,
		"exp": time.Now().Add(-time.Minute).Unix(),
	}).SignedString(auth.JWTSecret())
	if err != nil {
		t.Fatalf("sign expired JWT: %v", err)
	}

	for _, tc := range []struct{ name, token string }{
		{name: "malformed", token: "not-a-jwt"},
		{name: "expired", token: expired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, testServer.URL+"/auth/logout", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: tc.token})
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("logout request: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("logout status=%d, want 401", resp.StatusCode)
			}
			for _, cookie := range resp.Cookies() {
				if cookie.Name == auth.AuthCookieName && cookie.MaxAge < 0 {
					return
				}
			}
			t.Fatalf("logout response did not clear %s cookie", auth.AuthCookieName)
		})
	}
}

func TestAnonymousPublicRoutes(t *testing.T) {
	for _, tc := range []struct{ path, reason string }{
		{"/health", "process liveness"},
		{"/readyz", "database/service readiness"},
		{"/healthz", "readiness compatibility alias"},
		{"/api/config", "public client bootstrap configuration"},
	} {
		resp, err := http.Get(testServer.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("anonymous GET %s status=%d, want 200 (%s)", tc.path, resp.StatusCode, tc.reason)
		}
		t.Logf("anonymous GET %s -> %d; public reason: %s", tc.path, resp.StatusCode, tc.reason)
	}
}

func TestDeleteMemberClosesOnlyThatWorkspaceConnection(t *testing.T) {
	userID, memberID, otherWorkspaceID, token := setupRevocationMember(t)
	baseline := testHub.Snapshot()["connections"].(int)
	mainConn := connectRevocationWS(t, token, testWorkspaceID)
	defer mainConn.Close()
	otherConn := connectRevocationWS(t, token, otherWorkspaceID)
	defer otherConn.Close()
	waitForHubConnections(t, baseline+2)

	started := time.Now()
	resp := authRequest(t, http.MethodDelete, "/api/workspaces/"+testWorkspaceID+"/members/"+memberID, nil)
	responseElapsed := time.Since(started)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete member status=%d, want 204", resp.StatusCode)
	}
	closeElapsed := expectWebSocketClosed(t, mainConn, started)
	expectWebSocketStillOpen(t, otherConn)
	t.Logf("member delete HTTP %d in %s; target workspace closed in %s; other workspace remained connected", resp.StatusCode, responseElapsed, closeElapsed)
	_ = userID
}

func TestLeaveWorkspaceClosesOnlyThatWorkspaceConnection(t *testing.T) {
	_, _, otherWorkspaceID, token := setupRevocationMember(t)
	baseline := testHub.Snapshot()["connections"].(int)
	mainConn := connectRevocationWS(t, token, testWorkspaceID)
	defer mainConn.Close()
	otherConn := connectRevocationWS(t, token, otherWorkspaceID)
	defer otherConn.Close()
	waitForHubConnections(t, baseline+2)

	started := time.Now()
	req, err := http.NewRequest(http.MethodPost, testServer.URL+"/api/workspaces/"+testWorkspaceID+"/leave", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	responseElapsed := time.Since(started)
	if err != nil {
		t.Fatalf("leave workspace: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("leave status=%d, want 204", resp.StatusCode)
	}
	closeElapsed := expectWebSocketClosed(t, mainConn, started)
	expectWebSocketStillOpen(t, otherConn)
	t.Logf("workspace leave HTTP %d in %s; target workspace closed in %s; other workspace remained connected", resp.StatusCode, responseElapsed, closeElapsed)
}

func setupRevocationMember(t *testing.T) (userID, memberID, otherWorkspaceID, token string) {
	t.Helper()
	ctx := context.Background()
	email := uuid.NewString() + "@revocation-test.invalid"
	if err := testPool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('revocation test', $1) RETURNING id`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	workspaceSlug := "revocation-" + uuid.NewString()
	if err := testPool.QueryRow(ctx, `INSERT INTO workspace (name, slug, description) VALUES ('revocation test', $1, '') RETURNING id`, workspaceSlug).Scan(&otherWorkspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'owner'), ($1, $3, 'member')`, otherWorkspaceID, testUserID, userID); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member') RETURNING id`, testWorkspaceID, userID).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	token, err := generateTestJWT(userID, email, "revocation test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM workspace WHERE id = $1`, otherWorkspaceID)
		_, _ = testPool.Exec(ctx, `DELETE FROM "user" WHERE id = $1`, userID)
	})
	return
}

func connectRevocationWS(t *testing.T, token, workspaceID string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws?workspace_id=" + workspaceID
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Cookie": {auth.AuthCookieName + "=" + token}})
	if err != nil {
		t.Fatalf("websocket connect workspace %s: %v", workspaceID, err)
	}
	resp.Body.Close()
	return conn
}

func waitForHubConnections(t *testing.T, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if testHub.Snapshot()["connections"].(int) >= count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("hub did not reach %d connections: %v", count, testHub.Snapshot())
}

func waitForNoHubConnections(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if testHub.Snapshot()["connections"].(int) == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("hub did not drain previous connections: %v", testHub.Snapshot())
}

func expectWebSocketClosed(t *testing.T, conn *websocket.Conn, started time.Time) time.Duration {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	if err == nil {
		t.Fatal("websocket remained open")
	}
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatalf("read timed out instead of observing close: %v", err)
	}
	elapsed := time.Since(started)
	if elapsed > 2*time.Second {
		t.Fatalf("websocket close took %s", elapsed)
	}
	return elapsed
}

func expectWebSocketStillOpen(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _, err := conn.ReadMessage()
	timeout, ok := err.(net.Error)
	if !ok || !timeout.Timeout() {
		t.Fatalf("unrelated workspace connection error=%v, want read timeout with live connection", err)
	}
}

func TestDeleteMemberClosesWorkspaceWebSocket(t *testing.T) {
	ctx := context.Background()
	var userID, memberID string
	if err := testPool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('ws revoke', $1) RETURNING id`, uuid.NewString()+"@blind.test").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	defer testPool.Exec(ctx, `DELETE FROM "user" WHERE id = $1`, userID)
	if err := testPool.QueryRow(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member') RETURNING id`, testWorkspaceID, userID).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	token, err := generateTestJWT(userID, "ws-revoke@blind.test", "ws revoke")
	if err != nil {
		t.Fatal(err)
	}
	wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws?workspace_id=" + testWorkspaceID
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Cookie": {auth.AuthCookieName + "=" + token},
	})
	if err != nil {
		t.Fatalf("websocket connect: %v", err)
	}
	defer conn.Close()
	defer resp.Body.Close()

	req, err := http.NewRequest(http.MethodDelete, testServer.URL+"/api/workspaces/"+testWorkspaceID+"/members/"+memberID, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	deleteResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete member request: %v", err)
	}
	deleteResp.Body.Close()
	if deleteResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete member status = %d, want 204", deleteResp.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("workspace websocket remained open after member removal")
	}
}

func setupIntegrationTestFixture(ctx context.Context, pool *pgxpool.Pool) (string, string, error) {
	if err := cleanupIntegrationTestFixture(ctx, pool); err != nil {
		return "", "", err
	}

	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO "user" (name, email)
		VALUES ($1, $2)
		RETURNING id
	`, integrationTestName, integrationTestEmail).Scan(&userID); err != nil {
		return "", "", err
	}

	var workspaceID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO workspace (name, slug, description)
		VALUES ($1, $2, $3)
		RETURNING id
	`, "Integration Tests", integrationTestWorkspaceSlug, "Temporary workspace for router integration tests").Scan(&workspaceID); err != nil {
		return "", "", err
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO member (workspace_id, user_id, role)
		VALUES ($1, $2, 'owner')
	`, workspaceID, userID); err != nil {
		return "", "", err
	}

	var runtimeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_runtime (
			workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, last_seen_at
		)
		VALUES ($1, NULL, $2, 'cloud', $3, 'online', $4, '{}'::jsonb, now())
		RETURNING id
	`, workspaceID, "Integration Test Runtime", "integration_test_runtime", "Integration test runtime").Scan(&runtimeID); err != nil {
		return "", "", err
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO agent (
			workspace_id, name, description, runtime_mode, runtime_config,
			runtime_id, visibility, max_concurrent_tasks, owner_id
		)
		VALUES ($1, $2, '', 'cloud', '{}'::jsonb, $3, 'workspace', 1, $4)
	`, workspaceID, "Integration Test Agent", runtimeID, userID); err != nil {
		return "", "", err
	}

	return userID, workspaceID, nil
}

func cleanupIntegrationTestFixture(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `DELETE FROM squad WHERE workspace_id = (SELECT id FROM workspace WHERE slug = $1)`, integrationTestWorkspaceSlug); err != nil {
		return err
	}
	// The owner-binding delete guard requires its agent to be retired first.
	var hasBindingTable bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.aido_owner_binding') IS NOT NULL`).Scan(&hasBindingTable); err != nil {
		return err
	}
	if hasBindingTable {
		rows, err := pool.Query(ctx, `SELECT id::text FROM agent WHERE workspace_id = (SELECT id FROM workspace WHERE slug = $1)`, integrationTestWorkspaceSlug)
		if err != nil {
			return err
		}
		var agentIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			agentIDs = append(agentIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, id := range agentIDs {
			if _, err := pool.Exec(ctx, `DELETE FROM agent WHERE id = $1`, id); err != nil {
				return err
			}
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM workspace WHERE slug = $1`, integrationTestWorkspaceSlug); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM "user" WHERE email = $1`, integrationTestEmail); err != nil {
		return err
	}
	return nil
}

// Helper to make authenticated requests
func authRequest(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, testServer.URL+path, bodyReader)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	return resp
}

func TestTaskTokenCannotUseHumanAdministrationRoutes(t *testing.T) {
	ctx := context.Background()
	var initiatorID string
	err := testPool.QueryRow(ctx, `
		INSERT INTO "user" (name, email) VALUES ('Task token Task Initiator', 'task-token-task-initiator@multica.test')
		RETURNING id
	`).Scan(&initiatorID)
	if err != nil {
		t.Fatalf("create task initiator: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, initiatorID) })
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'admin')`, testWorkspaceID, initiatorID); err != nil {
		t.Fatalf("add task initiator member: %v", err)
	}
	var taskID, agentID string
	err = testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, initiator_user_id)
		SELECT id, runtime_id, 'queued', 0, $2
		FROM agent WHERE workspace_id = $1
		ORDER BY created_at LIMIT 1
		RETURNING id, agent_id
	`, testWorkspaceID, initiatorID).Scan(&taskID, &agentID)
	if err != nil {
		t.Fatalf("create task fixture: %v", err)
	}
	var taskRuntimeID string
	if err := testPool.QueryRow(ctx, `SELECT runtime_id FROM agent WHERE id=$1`, agentID).Scan(&taskRuntimeID); err != nil {
		t.Fatalf("load task runtime: %v", err)
	}
	token, err := auth.GenerateAgentTaskToken()
	if err != nil {
		t.Fatalf("generate task token: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO task_token (token_hash, task_id, agent_id, workspace_id, user_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + interval '1 hour')
	`, auth.HashToken(token), taskID, agentID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("create task token fixture: %v", err)
	}
	baseTaskToken := token
	const privateAgentName = "Task token Private Fixture Agent"
	var privateAgentID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, description, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
		SELECT $1, $2, '', 'cloud', '{}'::jsonb, runtime_id, 'private', 1, $3
		FROM agent WHERE id = $4
		RETURNING id
	`, testWorkspaceID, privateAgentName, testUserID, agentID).Scan(&privateAgentID); err != nil {
		t.Fatalf("create private agent fixture: %v", err)
	}
	taskRequest := func(method, path string, body any) *http.Response {
		t.Helper()
		var bodyReader io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			bodyReader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, testServer.URL+path, bodyReader)
		if err != nil {
			t.Fatalf("create request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		return resp
	}

	// A task token may delegate to a private bot while retaining the original
	// human initiator separately from the agent comment author.
	var delegatedIssueID string
	if err := testPool.QueryRow(ctx, `INSERT INTO issue(workspace_id,creator_type,creator_id,title) VALUES($1,'member',$2,'Task token bot delegation') RETURNING id`, testWorkspaceID, initiatorID).Scan(&delegatedIssueID); err != nil {
		t.Fatalf("create delegation issue: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, delegatedIssueID) })
	for _, path := range []string{
		"/api/issues/" + delegatedIssueID,
		"/api/issues/" + delegatedIssueID + "/comments",
		"/api/issues/" + delegatedIssueID + "/metadata",
		"/api/autopilots/",
		"/api/agents",
		"/api/squads",
	} {
		resp := taskRequest(http.MethodGet, path, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("task-token CLI read %s status=%d, want 200", path, resp.StatusCode)
		}
	}
	attachmentProbe := taskRequest(http.MethodGet, "/api/attachments/"+uuid.NewString()+"/download", nil)
	attachmentProbe.Body.Close()
	if attachmentProbe.StatusCode != http.StatusNotFound {
		t.Errorf("task-token attachment route status=%d, want 404 for absent fixture", attachmentProbe.StatusCode)
	}
	delegatedComment := taskRequest(http.MethodPost, "/api/issues/"+delegatedIssueID+"/comments", map[string]string{
		"content": "[@" + privateAgentName + "](mention://agent/" + privateAgentID + ") please inspect",
	})
	delegatedCommentBody, _ := io.ReadAll(delegatedComment.Body)
	delegatedComment.Body.Close()
	if delegatedComment.StatusCode != http.StatusCreated {
		t.Fatalf("bot mention of private agent status=%d body=%s, want 201", delegatedComment.StatusCode, delegatedCommentBody)
	}
	var authorType, authorID string
	if err := testPool.QueryRow(ctx, `SELECT author_type,author_id FROM comment WHERE issue_id=$1 ORDER BY created_at DESC LIMIT 1`, delegatedIssueID).Scan(&authorType, &authorID); err != nil {
		t.Fatalf("read delegated comment author: %v", err)
	}
	if authorType != "agent" || authorID != agentID {
		t.Fatalf("task-token comment impersonated a human: author_type=%s author_id=%s", authorType, authorID)
	}
	var delegatedTasks int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, delegatedIssueID, privateAgentID).Scan(&delegatedTasks); err != nil {
		t.Fatalf("count delegated tasks: %v", err)
	}
	if delegatedTasks != 1 {
		t.Fatalf("private bot mention queued %d tasks, want 1", delegatedTasks)
	}
	var delegatedInitiator pgtype.UUID
	if err := testPool.QueryRow(ctx, `SELECT initiator_user_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, delegatedIssueID, privateAgentID).Scan(&delegatedInitiator); err != nil {
		t.Fatalf("read delegated task initiator: %v", err)
	}
	if !delegatedInitiator.Valid || delegatedInitiator.String() != initiatorID {
		t.Fatalf("delegated task initiator=%s valid=%v, want original requester %s", delegatedInitiator.String(), delegatedInitiator.Valid, initiatorID)
	}

	// Assignment and creation initiated by a task token must carry the stored
	// human requester, rather than substituting the issue creator or token owner.
	var assignmentIssueID string
	var assignmentIssueNumber int32
	if err := testPool.QueryRow(ctx, `UPDATE workspace SET issue_counter=GREATEST(issue_counter,(SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$1)) WHERE id=$1 RETURNING issue_counter`, testWorkspaceID).Scan(&assignmentIssueNumber); err != nil {
		t.Fatalf("increment assignment issue number: %v", err)
	}
	if err := testPool.QueryRow(ctx, `INSERT INTO issue(workspace_id,creator_type,creator_id,title,number) VALUES($1,'member',$2,'Task token delegated assignment',$3) RETURNING id`, testWorkspaceID, testUserID, assignmentIssueNumber).Scan(&assignmentIssueID); err != nil {
		t.Fatalf("create assignment issue: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, assignmentIssueID) })
	assignmentResp := taskRequest(http.MethodPut, "/api/issues/"+assignmentIssueID, map[string]any{
		"assignee_type": "agent", "assignee_id": privateAgentID, "status": "todo",
	})
	assignmentResp.Body.Close()
	if assignmentResp.StatusCode != http.StatusOK {
		t.Fatalf("task-token assignment status=%d, want 200", assignmentResp.StatusCode)
	}
	var assignedInitiator pgtype.UUID
	if err := testPool.QueryRow(ctx, `SELECT initiator_user_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 ORDER BY created_at DESC LIMIT 1`, assignmentIssueID, privateAgentID).Scan(&assignedInitiator); err != nil {
		t.Fatalf("read assignment initiator: %v", err)
	}
	if !assignedInitiator.Valid || assignedInitiator.String() != initiatorID {
		t.Fatalf("assignment initiator=%s valid=%v, want original requester %s", assignedInitiator.String(), assignedInitiator.Valid, initiatorID)
	}

	createdIssueResp := taskRequest(http.MethodPost, "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "Task token delegated create", "status": "todo", "priority": "medium",
		"assignee_type": "agent", "assignee_id": privateAgentID,
	})
	createdIssueBody, _ := io.ReadAll(createdIssueResp.Body)
	createdIssueResp.Body.Close()
	if createdIssueResp.StatusCode != http.StatusCreated {
		t.Fatalf("task-token issue create status=%d body=%s, want 201", createdIssueResp.StatusCode, createdIssueBody)
	}
	var createdIssue struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createdIssueBody, &createdIssue); err != nil || createdIssue.ID == "" {
		t.Fatalf("decode delegated issue response: id=%q err=%v", createdIssue.ID, err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, createdIssue.ID) })
	var createdInitiator pgtype.UUID
	if err := testPool.QueryRow(ctx, `SELECT initiator_user_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 ORDER BY created_at DESC LIMIT 1`, createdIssue.ID, privateAgentID).Scan(&createdInitiator); err != nil {
		t.Fatalf("read create initiator: %v", err)
	}
	if !createdInitiator.Valid || createdInitiator.String() != initiatorID {
		t.Fatalf("create initiator=%s valid=%v, want original requester %s", createdInitiator.String(), createdInitiator.Valid, initiatorID)
	}

	// Unknown requester must not disable bot-to-bot delegation. The delegated
	// task's requester remains NULL instead of inheriting the issue creator.
	var noRequesterTaskID string
	if err := testPool.QueryRow(ctx, `INSERT INTO agent_task_queue(agent_id,runtime_id,status,priority) VALUES($1,$2,'queued',0) RETURNING id`, agentID, taskRuntimeID).Scan(&noRequesterTaskID); err != nil {
		t.Fatalf("create no-requester task: %v", err)
	}
	noRequesterToken, err := auth.GenerateAgentTaskToken()
	if err != nil {
		t.Fatalf("generate no-requester token: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO task_token(token_hash,task_id,agent_id,workspace_id,user_id,expires_at) VALUES($1,$2,$3,$4,$5,now()+interval '1 hour')`, auth.HashToken(noRequesterToken), noRequesterTaskID, agentID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("create no-requester token: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM task_token WHERE task_id=$1`, noRequesterTaskID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, noRequesterTaskID)
	})
	token = noRequesterToken
	noRequesterCreate := taskRequest(http.MethodPost, "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "Task token no-requester delegation", "status": "todo", "priority": "medium",
		"assignee_type": "agent", "assignee_id": privateAgentID,
	})
	noRequesterBody, _ := io.ReadAll(noRequesterCreate.Body)
	noRequesterCreate.Body.Close()
	if noRequesterCreate.StatusCode != http.StatusCreated {
		t.Fatalf("no-requester bot delegation status=%d body=%s, want 201", noRequesterCreate.StatusCode, noRequesterBody)
	}
	var noRequesterIssue struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(noRequesterBody, &noRequesterIssue); err != nil || noRequesterIssue.ID == "" {
		t.Fatalf("decode no-requester issue response: id=%q err=%v", noRequesterIssue.ID, err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, noRequesterIssue.ID)
	})
	var noRequesterInitiator pgtype.UUID
	if err := testPool.QueryRow(ctx, `SELECT initiator_user_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 ORDER BY created_at DESC LIMIT 1`, noRequesterIssue.ID, privateAgentID).Scan(&noRequesterInitiator); err != nil {
		t.Fatalf("read no-requester initiator: %v", err)
	}
	if noRequesterInitiator.Valid {
		t.Fatalf("no-requester delegation inherited initiator %s", noRequesterInitiator.String())
	}

	wsPath := "/api/workspaces/" + testWorkspaceID
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPatch, wsPath + "/members/" + testUserID, map[string]string{"role": "admin"}},
		{http.MethodPost, wsPath + "/members", map[string]string{"email": "not-sent@example.test", "role": "member"}},
		{http.MethodPost, wsPath + "/join-codes", map[string]string{"role": "owner"}},
		{http.MethodGet, "/api/tokens/", nil},
		{http.MethodPost, "/api/tokens/", map[string]string{"name": "blocked-test"}},
		{http.MethodDelete, "/api/tokens/" + uuid.NewString(), nil},
	} {
		resp := taskRequest(tc.method, tc.path, tc.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("task token %s %s status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Human-only APIs and runtime-local-skill polling must reject a task
	// capability even when the supplied workspace/runtime IDs are valid.
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPatch, "/api/me", map[string]string{"name": "spoofed"}},
		{http.MethodPost, "/api/workspaces", map[string]string{"name": "blocked"}},
		{http.MethodPatch, "/api/runtimes/" + taskRuntimeID + "/", map[string]string{"visibility": "public"}},
		{http.MethodPost, "/api/runtimes/" + taskRuntimeID + "/update", map[string]string{}},
		{http.MethodPost, "/api/runtimes/" + taskRuntimeID + "/local-skills", map[string]string{}},
		{http.MethodGet, "/api/runtimes/" + taskRuntimeID + "/local-skills/fake-request", nil},
		{http.MethodPost, "/api/runtimes/" + taskRuntimeID + "/local-skills/import", map[string]string{}},
		{http.MethodGet, "/api/runtimes/" + taskRuntimeID + "/local-skills/import/fake-request", nil},
	} {
		resp := taskRequest(tc.method, tc.path, tc.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("task token %s %s status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	token = baseTaskToken
	privateDetail := taskRequest(http.MethodGet, "/api/agents/"+privateAgentID, nil)
	privateDetailBody, _ := io.ReadAll(privateDetail.Body)
	privateDetail.Body.Close()
	if privateDetail.StatusCode != http.StatusOK {
		t.Errorf("task token with two allowed principals could not read private agent: status=%d body=%s", privateDetail.StatusCode, privateDetailBody)
	}
	privateUpdate := taskRequest(http.MethodPut, "/api/agents/"+privateAgentID, map[string]string{"description": "should be denied"})
	privateUpdateBody, _ := io.ReadAll(privateUpdate.Body)
	privateUpdate.Body.Close()
	if privateUpdate.StatusCode != http.StatusOK {
		t.Errorf("task token with two allowed principals could not update private agent: status=%d body=%s", privateUpdate.StatusCode, privateUpdateBody)
	}
	var privateOwnerTaskID string
	if err := testPool.QueryRow(ctx, `INSERT INTO agent_task_queue(agent_id,runtime_id,status,priority,initiator_user_id) VALUES($1,$2,'queued',0,$3) RETURNING id`, agentID, taskRuntimeID, testUserID).Scan(&privateOwnerTaskID); err != nil {
		t.Fatalf("create owner-requested task: %v", err)
	}
	privateOwnerTaskToken, err := auth.GenerateAgentTaskToken()
	if err != nil {
		t.Fatalf("generate owner-requested task token: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO task_token(token_hash,task_id,agent_id,workspace_id,user_id,expires_at) VALUES($1,$2,$3,$4,$5,now()+interval '1 hour')`, auth.HashToken(privateOwnerTaskToken), privateOwnerTaskID, agentID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("create owner-requested task token: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM task_token WHERE task_id=$1`, privateOwnerTaskID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, privateOwnerTaskID)
	})
	token = privateOwnerTaskToken
	allowedPrivateRead := taskRequest(http.MethodGet, "/api/agents/"+privateAgentID, nil)
	allowedPrivateRead.Body.Close()
	if allowedPrivateRead.StatusCode != http.StatusOK {
		t.Errorf("task token with two allowed principals could not read private agent: status=%d", allowedPrivateRead.StatusCode)
	}
	allowedPrivateUpdate := taskRequest(http.MethodPut, "/api/agents/"+privateAgentID, map[string]string{"description": "both private principals permitted"})
	allowedPrivateUpdate.Body.Close()
	if allowedPrivateUpdate.StatusCode != http.StatusOK {
		t.Errorf("task token with two allowed principals could not update private agent: status=%d", allowedPrivateUpdate.StatusCode)
	}
	token = baseTaskToken
	privateEnv := taskRequest(http.MethodGet, "/api/agents/"+privateAgentID+"/env", nil)
	privateEnv.Body.Close()
	if privateEnv.StatusCode != http.StatusForbidden {
		t.Errorf("task token read of private agent environment status=%d, want 403", privateEnv.StatusCode)
	}
	var linkedChatID, requesterChatID, unrelatedChatID string
	if err := testPool.QueryRow(ctx, `INSERT INTO chat_session(workspace_id,agent_id,creator_id,title) VALUES($1,$2,$3,'linked requester chat') RETURNING id`, testWorkspaceID, agentID, initiatorID).Scan(&linkedChatID); err != nil {
		t.Fatalf("create linked chat: %v", err)
	}
	if err := testPool.QueryRow(ctx, `INSERT INTO chat_session(workspace_id,agent_id,creator_id,title) VALUES($1,$2,$3,'unlinked requester chat') RETURNING id`, testWorkspaceID, agentID, initiatorID).Scan(&requesterChatID); err != nil {
		t.Fatalf("create unlinked requester chat: %v", err)
	}
	if err := testPool.QueryRow(ctx, `INSERT INTO chat_session(workspace_id,agent_id,creator_id,title) VALUES($1,$2,$3,'owner personal chat') RETURNING id`, testWorkspaceID, agentID, testUserID).Scan(&unrelatedChatID); err != nil {
		t.Fatalf("create unrelated chat: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM chat_session WHERE id IN ($1,$2,$3)`, linkedChatID, requesterChatID, unrelatedChatID)
	})
	if _, err := testPool.Exec(ctx, `UPDATE agent_task_queue SET chat_session_id=$2 WHERE id=$1`, taskID, linkedChatID); err != nil {
		t.Fatalf("link task chat: %v", err)
	}
	linkedChatResp := taskRequest(http.MethodGet, "/api/chat/sessions/"+linkedChatID, nil)
	linkedChatResp.Body.Close()
	if linkedChatResp.StatusCode != http.StatusOK {
		t.Errorf("task token could not read its linked chat: status=%d", linkedChatResp.StatusCode)
	}
	requesterChatResp := taskRequest(http.MethodGet, "/api/chat/sessions/"+requesterChatID, nil)
	requesterChatResp.Body.Close()
	if requesterChatResp.StatusCode != http.StatusOK {
		t.Errorf("task token could not read unlinked chat owned by requester: status=%d", requesterChatResp.StatusCode)
	}
	unrelatedChatResp := taskRequest(http.MethodGet, "/api/chat/sessions/"+unrelatedChatID, nil)
	unrelatedChatResp.Body.Close()
	if unrelatedChatResp.StatusCode != http.StatusForbidden {
		t.Errorf("task token read of unrelated personal chat status=%d, want 403", unrelatedChatResp.StatusCode)
	}

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/chat/sessions", map[string]string{"agent_id": agentID, "title": "task personal session"}},
		{http.MethodPatch, "/api/chat/sessions/" + uuid.NewString(), map[string]string{"title": "task rename"}},
		{http.MethodDelete, "/api/chat/sessions/" + uuid.NewString(), nil},
	} {
		resp := taskRequest(tc.method, tc.path, tc.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("task token %s %s status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}
	chatListResp := taskRequest(http.MethodGet, "/api/chat/sessions", nil)
	chatListBody, _ := io.ReadAll(chatListResp.Body)
	chatListResp.Body.Close()
	if chatListResp.StatusCode != http.StatusOK || !strings.Contains(string(chatListBody), linkedChatID) || !strings.Contains(string(chatListBody), requesterChatID) || strings.Contains(string(chatListBody), unrelatedChatID) {
		t.Errorf("task token chat list is not limited to linked session: status=%d body=%s", chatListResp.StatusCode, chatListBody)
	}

	// A task without a requester can resolve a private delegation target by
	// ID and name only; it must not receive that agent's settings.
	token = noRequesterToken
	// Agent-facing reads used by the CLI remain available with the task token.
	for _, path := range []string{"/api/agents", "/api/squads"} {
		resp := taskRequest(http.MethodGet, path, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("task token GET %s status = %d, want 200", path, resp.StatusCode)
		}
		if path == "/api/agents" {
			if !strings.Contains(string(body), "Integration Test Agent") {
				t.Errorf("task token lost workspace-visible agent from list")
			}
			var rows []map[string]json.RawMessage
			if err := json.Unmarshal(body, &rows); err != nil {
				t.Errorf("decode task-token agent list: %v", err)
			} else {
				for _, row := range rows {
					var listedID string
					_ = json.Unmarshal(row["id"], &listedID)
					if listedID == privateAgentID && (len(row) != 2 || row["name"] == nil) {
						t.Errorf("private delegation lookup exposed fields beyond ID/name: %v", row)
					}
				}
			}
		}
	}
	token = baseTaskToken

	// Reverse principal direction: a member-owned runtime must not gain the
	// workspace owner's private-agent visibility just because the owner
	// initiated its task. The effective task principal is the less privileged
	// of the requester and runtime credential owner.
	var memberRuntimeID, memberAgentID, memberTaskID string
	var runtimeOwnerID string
	if err := testPool.QueryRow(ctx, `INSERT INTO "user" (name,email) VALUES ('Task token Runtime Owner','task-token-runtime-owner-'||gen_random_uuid()||'@example.test') RETURNING id`).Scan(&runtimeOwnerID); err != nil {
		t.Fatalf("create runtime owner: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id,user_id,role) VALUES ($1,$2,'member')`, testWorkspaceID, runtimeOwnerID); err != nil {
		t.Fatalf("add runtime owner member: %v", err)
	}
	memberDaemonID := uuid.NewString()
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_runtime (workspace_id, daemon_id, name, runtime_mode, provider, status, owner_id, last_seen_at)
		VALUES ($1, $2, 'Task token member runtime', 'local', 'opencode', 'offline', $3, now()) RETURNING id
	`, testWorkspaceID, memberDaemonID, runtimeOwnerID).Scan(&memberRuntimeID); err != nil {
		t.Fatalf("create member runtime: %v", err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
		VALUES ($1, 'Task token member bot', 'local', '{}'::jsonb, $2, 'private', 1, $3) RETURNING id
	`, testWorkspaceID, memberRuntimeID, runtimeOwnerID).Scan(&memberAgentID); err != nil {
		t.Fatalf("create member agent: %v", err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, initiator_user_id)
		VALUES ($1, $2, 'queued', 0, $3) RETURNING id
	`, memberAgentID, memberRuntimeID, testUserID).Scan(&memberTaskID); err != nil {
		t.Fatalf("create cross-principal task: %v", err)
	}
	memberTaskToken, err := auth.GenerateAgentTaskToken()
	if err != nil {
		t.Fatalf("generate member task token: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO task_token (token_hash, task_id, agent_id, workspace_id, user_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + interval '1 hour')
	`, auth.HashToken(memberTaskToken), memberTaskID, memberAgentID, testWorkspaceID, runtimeOwnerID); err != nil {
		t.Fatalf("create member task token: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM task_token WHERE task_id = $1`, memberTaskID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, memberTaskID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id = $1`, memberAgentID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id = $1`, memberRuntimeID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id=$1`, runtimeOwnerID)
	})
	token = memberTaskToken
	reverseResp := taskRequest(http.MethodGet, "/api/agents", nil)
	reverseBody, _ := io.ReadAll(reverseResp.Body)
	reverseResp.Body.Close()
	var reverseRows []map[string]json.RawMessage
	if err := json.Unmarshal(reverseBody, &reverseRows); err != nil {
		t.Errorf("decode reverse task-token agent list: %v", err)
	}
	for _, row := range reverseRows {
		var listedID string
		_ = json.Unmarshal(row["id"], &listedID)
		if listedID == privateAgentID && (len(row) != 2 || row["name"] == nil) {
			t.Errorf("member task exposed private-agent settings: %v", row)
		}
	}
	if reverseResp.StatusCode != http.StatusOK {
		t.Errorf("member task agent list status=%d, want 200", reverseResp.StatusCode)
	}

	// Task credentials never mutate membership or roles, even when an owner
	// started the task.
	var squadID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO squad (workspace_id, name, description, leader_id, creator_id)
		VALUES ($1, 'Task token CLI Fixture', '', $2, $3) RETURNING id
	`, testWorkspaceID, agentID, testUserID).Scan(&squadID); err != nil {
		t.Fatalf("create squad fixture: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO squad_member (squad_id, member_type, member_id, role) VALUES ($1, 'agent', $2, 'member')`, squadID, agentID); err != nil {
		t.Fatalf("create squad member fixture: %v", err)
	}
	var ownerTaskID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, initiator_user_id)
		SELECT id, runtime_id, 'queued', 0, $2 FROM agent WHERE id = $1 RETURNING id
	`, agentID, testUserID).Scan(&ownerTaskID); err != nil {
		t.Fatalf("create owner task fixture: %v", err)
	}
	ownerTaskToken, err := auth.GenerateAgentTaskToken()
	if err != nil {
		t.Fatalf("generate owner task token: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO task_token (token_hash, task_id, agent_id, workspace_id, user_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + interval '1 hour')
	`, auth.HashToken(ownerTaskToken), ownerTaskID, agentID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("create owner task token fixture: %v", err)
	}
	token = ownerTaskToken
	roleResp := taskRequest(http.MethodPatch, "/api/squads/"+squadID+"/members/role", map[string]string{
		"member_type": "agent", "member_id": agentID, "role": "leader",
	})
	roleResp.Body.Close()
	if roleResp.StatusCode != http.StatusForbidden {
		t.Fatalf("task-token squad role update status = %d, want 403", roleResp.StatusCode)
	}
}

func readJSON(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
}

func generateTestJWT(userID, email, name string) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":   userID,
		"jti":   uuid.NewString(),
		"email": email,
		"name":  name,
		"exp":   time.Now().Add(72 * time.Hour).Unix(),
		"iat":   time.Now().Unix(),
	})
	return token.SignedString(auth.JWTSecret())
}

// ---- Health ----

func TestHealth(t *testing.T) {
	resp, err := http.Get(testServer.URL + "/health")
	if err != nil {
		t.Fatalf("health check failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var result map[string]string
	json.NewDecoder(resp.Body).Decode(&result)
	if result["status"] != "ok" {
		t.Fatalf("expected status ok, got %s", result["status"])
	}
}

func TestReadinessEndpoints(t *testing.T) {
	for _, path := range []string{"/readyz", "/healthz"} {
		t.Run(path, func(t *testing.T) {
			resp, err := http.Get(testServer.URL + path)
			if err != nil {
				t.Fatalf("readiness check failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200, got %d", resp.StatusCode)
			}

			var result struct {
				Status string            `json:"status"`
				Checks map[string]string `json:"checks"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if result.Status != "ok" {
				t.Fatalf("expected status ok, got %s", result.Status)
			}
			if result.Checks["db"] != "ok" {
				t.Fatalf("expected db check ok, got %s", result.Checks["db"])
			}
			if result.Checks["migrations"] != "ok" {
				t.Fatalf("expected migrations check ok, got %s", result.Checks["migrations"])
			}
		})
	}
}

func TestConfigRouteIsPublic(t *testing.T) {
	resp, err := http.Get(testServer.URL + "/api/config")
	if err != nil {
		t.Fatalf("config request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
	}

	var result struct {
		CdnDomain string `json:"cdn_domain"`
	}
	readJSON(t, resp, &result)
}

// ---- Auth ----

func TestLegacyAuthRoutesRemoved(t *testing.T) {
	for _, path := range []string{"/auth/send" + "-code", "/auth/verify" + "-code"} {
		resp, err := http.Post(testServer.URL+path, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("request to %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: expected 404, got %d", path, resp.StatusCode)
		}
	}
}

func TestProtectedRoutesRequireAuth(t *testing.T) {
	paths := []string{"/api/me", "/api/issues", "/api/agents", "/api/inbox", "/api/workspaces"}

	for _, path := range paths {
		resp, err := http.Get(testServer.URL + path)
		if err != nil {
			t.Fatalf("request to %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("%s: expected 401, got %d", path, resp.StatusCode)
		}
	}
}

func TestInvalidJWT(t *testing.T) {
	cases := []struct {
		name  string
		token string
	}{
		{"garbage token", "not-a-jwt"},
		{"empty token", ""},
		{"wrong secret", func() string {
			claims := jwt.MapClaims{"sub": "test", "exp": time.Now().Add(time.Hour).Unix()}
			t, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("wrong"))
			return t
		}()},
		{"expired token", func() string {
			claims := jwt.MapClaims{"sub": "test", "exp": time.Now().Add(-time.Hour).Unix()}
			t, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(auth.JWTSecret())
			return t
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", testServer.URL+"/api/me", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != 401 {
				t.Fatalf("expected 401, got %d", resp.StatusCode)
			}
		})
	}
}

// ---- Issues CRUD through full router ----

func TestIssuesCRUDThroughRouter(t *testing.T) {
	// Create
	resp := authRequest(t, "POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title":    "Integration test issue",
		"status":   "todo",
		"priority": "high",
	})
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("CreateIssue: expected 201, got %d: %s", resp.StatusCode, body)
	}

	var created map[string]any
	readJSON(t, resp, &created)
	issueID := created["id"].(string)
	if created["title"] != "Integration test issue" {
		t.Fatalf("expected title 'Integration test issue', got '%s'", created["title"])
	}

	// Get
	resp = authRequest(t, "GET", "/api/issues/"+issueID, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GetIssue: expected 200, got %d", resp.StatusCode)
	}
	var fetched map[string]any
	readJSON(t, resp, &fetched)
	if fetched["id"] != issueID {
		t.Fatalf("expected id %s, got %s", issueID, fetched["id"])
	}

	// Update status only — should preserve title
	resp = authRequest(t, "PUT", "/api/issues/"+issueID, map[string]any{
		"status": "in_progress",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("UpdateIssue: expected 200, got %d", resp.StatusCode)
	}
	var updated map[string]any
	readJSON(t, resp, &updated)
	if updated["status"] != "in_progress" {
		t.Fatalf("expected status 'in_progress', got '%s'", updated["status"])
	}
	if updated["title"] != "Integration test issue" {
		t.Fatalf("title should be preserved, got '%s'", updated["title"])
	}

	// Update title only — should preserve status
	resp = authRequest(t, "PUT", "/api/issues/"+issueID, map[string]any{
		"title": "Renamed integration issue",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("UpdateIssue title: expected 200, got %d", resp.StatusCode)
	}
	var updated2 map[string]any
	readJSON(t, resp, &updated2)
	if updated2["title"] != "Renamed integration issue" {
		t.Fatalf("expected title 'Renamed integration issue', got '%s'", updated2["title"])
	}
	if updated2["status"] != "in_progress" {
		t.Fatalf("status should be preserved, got '%s'", updated2["status"])
	}

	// List
	resp = authRequest(t, "GET", "/api/issues?workspace_id="+testWorkspaceID, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ListIssues: expected 200, got %d", resp.StatusCode)
	}
	var listResp map[string]any
	readJSON(t, resp, &listResp)
	total := listResp["total"].(float64)
	if total < 1 {
		t.Fatal("expected at least 1 issue")
	}

	// Delete
	resp = authRequest(t, "DELETE", "/api/issues/"+issueID, nil)
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("DeleteIssue: expected 204, got %d", resp.StatusCode)
	}

	// Verify deleted
	resp = authRequest(t, "GET", "/api/issues/"+issueID, nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("GetIssue after delete: expected 404, got %d", resp.StatusCode)
	}
}

// ---- Comments through full router ----

func TestCommentsThroughRouter(t *testing.T) {
	// Create issue
	resp := authRequest(t, "POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "Comment integration test",
	})
	var issue map[string]any
	readJSON(t, resp, &issue)
	issueID := issue["id"].(string)

	// Create comment
	resp = authRequest(t, "POST", "/api/issues/"+issueID+"/comments", map[string]any{
		"content": "Integration test comment",
		"type":    "comment",
	})
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("CreateComment: expected 201, got %d: %s", resp.StatusCode, body)
	}
	var comment map[string]any
	readJSON(t, resp, &comment)
	if comment["content"] != "Integration test comment" {
		t.Fatalf("expected content 'Integration test comment', got '%s'", comment["content"])
	}

	// Create second comment
	resp = authRequest(t, "POST", "/api/issues/"+issueID+"/comments", map[string]any{
		"content": "Second comment",
		"type":    "comment",
	})
	resp.Body.Close()

	// List comments
	resp = authRequest(t, "GET", "/api/issues/"+issueID+"/comments", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ListComments: expected 200, got %d", resp.StatusCode)
	}
	var comments []map[string]any
	readJSON(t, resp, &comments)
	if len(comments) != 2 {
		t.Fatalf("expected 2 comments, got %d", len(comments))
	}

	// Cleanup
	resp = authRequest(t, "DELETE", "/api/issues/"+issueID, nil)
	resp.Body.Close()
}

// ---- Agents through full router ----

func TestAgentsThroughRouter(t *testing.T) {
	// List
	resp := authRequest(t, "GET", "/api/agents?workspace_id="+testWorkspaceID, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ListAgents: expected 200, got %d", resp.StatusCode)
	}
	var agents []map[string]any
	readJSON(t, resp, &agents)
	if len(agents) < 1 {
		t.Fatal("expected at least 1 agent")
	}

	// Get
	agentID := agents[0]["id"].(string)
	resp = authRequest(t, "GET", "/api/agents/"+agentID, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GetAgent: expected 200, got %d", resp.StatusCode)
	}
	var agent map[string]any
	readJSON(t, resp, &agent)
	if agent["id"] != agentID {
		t.Fatalf("expected agent id %s, got %s", agentID, agent["id"])
	}

	// Update status
	resp = authRequest(t, "PUT", "/api/agents/"+agentID, map[string]any{
		"status": "idle",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("UpdateAgent: expected 200, got %d", resp.StatusCode)
	}
	var updated map[string]any
	readJSON(t, resp, &updated)
	if updated["status"] != "idle" {
		t.Fatalf("expected status 'idle', got '%s'", updated["status"])
	}
	// Name should be preserved
	if updated["name"] != agents[0]["name"] {
		t.Fatalf("name should be preserved, got '%s'", updated["name"])
	}
}

// ---- Workspaces through full router ----

func TestWorkspacesThroughRouter(t *testing.T) {
	// List
	resp := authRequest(t, "GET", "/api/workspaces", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ListWorkspaces: expected 200, got %d", resp.StatusCode)
	}
	var workspaces []map[string]any
	readJSON(t, resp, &workspaces)
	if len(workspaces) < 1 {
		t.Fatal("expected at least 1 workspace")
	}

	// Get
	wsID := workspaces[0]["id"].(string)
	resp = authRequest(t, "GET", "/api/workspaces/"+wsID, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GetWorkspace: expected 200, got %d", resp.StatusCode)
	}
	var ws map[string]any
	readJSON(t, resp, &ws)
	if ws["id"] != wsID {
		t.Fatalf("expected workspace id %s, got %s", wsID, ws["id"])
	}

	// Update
	resp = authRequest(t, "PUT", "/api/workspaces/"+wsID, map[string]any{
		"description": "Integration test update",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("UpdateWorkspace: expected 200, got %d", resp.StatusCode)
	}
	var updated map[string]any
	readJSON(t, resp, &updated)
	if updated["description"] != "Integration test update" {
		t.Fatalf("expected description 'Integration test update', got '%v'", updated["description"])
	}
	// Name should be preserved
	if updated["name"] != ws["name"] {
		t.Fatalf("name should be preserved")
	}

	// Members
	resp = authRequest(t, "GET", "/api/workspaces/"+wsID+"/members", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ListMembers: expected 200, got %d", resp.StatusCode)
	}
	var members []map[string]any
	readJSON(t, resp, &members)
	if len(members) < 1 {
		t.Fatal("expected at least 1 member")
	}
	// Verify member has user info
	if members[0]["email"] == nil || members[0]["email"] == "" {
		t.Fatal("member should have email field")
	}
	if members[0]["role"] == nil || members[0]["role"] == "" {
		t.Fatal("member should have role field")
	}
}

// TestDeleteWorkspaceRequiresOwner is a defense-in-depth regression test for the
// permission gate on DELETE /api/workspaces/{id}. It creates a separate workspace
// in which the integration test user is only an "admin" (not "owner") and asserts
// that DELETE returns 403, leaving the workspace intact. This guards against both
// router misconfiguration (missing middleware) and handler regressions.
func TestDeleteWorkspaceRequiresOwner(t *testing.T) {
	ctx := context.Background()

	const slug = "integration-tests-delete-403"
	// Best-effort cleanup from any prior run.
	_, _ = testPool.Exec(ctx, `DELETE FROM workspace WHERE slug = $1`, slug)

	var wsID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO workspace (name, slug, description)
		VALUES ($1, $2, $3)
		RETURNING id
	`, "Integration Tests Delete 403", slug, "DeleteWorkspace permission test").Scan(&wsID); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM workspace WHERE id = $1`, wsID)
	})

	if _, err := testPool.Exec(ctx, `
		INSERT INTO member (workspace_id, user_id, role)
		VALUES ($1, $2, 'admin')
	`, wsID, testUserID); err != nil {
		t.Fatalf("create admin member: %v", err)
	}

	req, err := http.NewRequest("DELETE", testServer.URL+"/api/workspaces/"+wsID, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Workspace-ID", wsID)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner DELETE, got %d", resp.StatusCode)
	}

	var exists bool
	if err := testPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspace WHERE id = $1)`, wsID).Scan(&exists); err != nil {
		t.Fatalf("verify workspace: %v", err)
	}
	if !exists {
		t.Fatal("workspace was deleted despite non-owner request")
	}
}

// ---- Inbox through full router ----

func TestInboxThroughRouter(t *testing.T) {
	resp := authRequest(t, "GET", "/api/inbox", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ListInbox: expected 200, got %d", resp.StatusCode)
	}
	var items []map[string]any
	readJSON(t, resp, &items)
	// Inbox may be empty, just verify it returns valid JSON array
	if items == nil {
		t.Fatal("expected non-nil inbox items array")
	}
}

// ---- 404 for non-existent resources ----

func TestNonExistentResources(t *testing.T) {
	fakeUUID := "00000000-0000-0000-0000-000000000000"

	cases := []struct {
		name string
		path string
	}{
		{"issue", "/api/issues/" + fakeUUID},
		{"agent", "/api/agents/" + fakeUUID},
		{"workspace", "/api/workspaces/" + fakeUUID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := authRequest(t, "GET", tc.path, nil)
			resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Fatalf("expected 404, got %d", resp.StatusCode)
			}
		})
	}
}

// ---- Invalid request bodies ----

func TestInvalidRequestBodies(t *testing.T) {
	resp := authRequest(t, "POST", "/api/issues?workspace_id="+testWorkspaceID, nil)
	defer resp.Body.Close()
	// Sending nil body should fail with 400
	if resp.StatusCode != 400 {
		// Some handlers may return 500 for nil body, that's acceptable too
		if resp.StatusCode != 500 {
			t.Fatalf("expected 400 or 500, got %d", resp.StatusCode)
		}
	}
}

// ---- WebSocket integration through full router ----

func TestWebSocketIntegration(t *testing.T) {
	// Connect WebSocket client (no token in URL — first-message auth)
	wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws?workspace_id=" + testWorkspaceID
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket connection failed: %v", err)
	}
	defer conn.Close()

	// First-message auth
	authMsg, _ := json.Marshal(map[string]any{
		"type":    "auth",
		"payload": map[string]string{"token": testToken},
	})
	if err := conn.WriteMessage(websocket.TextMessage, authMsg); err != nil {
		t.Fatalf("failed to send auth message: %v", err)
	}

	// Read auth_ack
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, ack, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("failed to read auth_ack: %v", err)
	}
	if !strings.Contains(string(ack), "auth_ack") {
		t.Fatalf("expected auth_ack, got %s", ack)
	}
	conn.SetReadDeadline(time.Time{})

	// Allow Hub goroutine to process the register and add client to room
	time.Sleep(100 * time.Millisecond)

	// Create an issue — this should trigger a WebSocket broadcast
	resp := authRequest(t, "POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title":  "WebSocket test issue",
		"status": "todo",
	})
	var issue map[string]any
	readJSON(t, resp, &issue)
	issueID := issue["id"].(string)

	// Read the WebSocket message
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("WebSocket read error: %v", err)
	}

	// Verify the message contains the issue event
	var wsMsg map[string]any
	if err := json.Unmarshal(msg, &wsMsg); err != nil {
		t.Fatalf("failed to parse WebSocket message: %v", err)
	}
	if wsMsg["type"] != "issue:created" {
		t.Fatalf("expected type 'issue:created', got '%s'", wsMsg["type"])
	}

	// Update the issue — should trigger another broadcast
	resp = authRequest(t, "PUT", "/api/issues/"+issueID, map[string]any{
		"status": "in_progress",
	})
	resp.Body.Close()

	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err = conn.ReadMessage()
	if err != nil {
		t.Fatalf("WebSocket read error on update: %v", err)
	}
	var updateMsg map[string]any
	json.Unmarshal(msg, &updateMsg)
	if updateMsg["type"] != "issue:updated" {
		t.Fatalf("expected type 'issue:updated', got '%s'", updateMsg["type"])
	}

	// Delete the issue — should trigger another broadcast
	resp = authRequest(t, "DELETE", "/api/issues/"+issueID, nil)
	resp.Body.Close()

	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err = conn.ReadMessage()
	if err != nil {
		t.Fatalf("WebSocket read error on delete: %v", err)
	}
	var deleteMsg map[string]any
	json.Unmarshal(msg, &deleteMsg)
	if deleteMsg["type"] != "issue:deleted" {
		t.Fatalf("expected type 'issue:deleted', got '%s'", deleteMsg["type"])
	}
}
