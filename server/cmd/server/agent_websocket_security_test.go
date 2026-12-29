package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPrivateAgentWebSocketEventIsOpaqueToWorkspaceMember(t *testing.T) {
	ctx := context.Background()
	var memberID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO "user" (name, email) VALUES ('WS Plain Member', 'ws-plain-member@multica.test') RETURNING id
	`).Scan(&memberID); err != nil {
		t.Fatalf("create websocket member: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, memberID) })
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, testWorkspaceID, memberID); err != nil {
		t.Fatalf("add websocket member: %v", err)
	}

	memberToken, err := generateTestJWT(memberID, "ws-plain-member@multica.test", "WS Plain Member")
	if err != nil {
		t.Fatalf("generate websocket member token: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws?workspace_id=" + testWorkspaceID
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket connection failed: %v", err)
	}
	defer conn.Close()
	authMsg, _ := json.Marshal(map[string]any{"type": "auth", "payload": map[string]string{"token": memberToken}})
	if err := conn.WriteMessage(websocket.TextMessage, authMsg); err != nil {
		t.Fatalf("send websocket auth: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, ack, err := conn.ReadMessage(); err != nil || !strings.Contains(string(ack), "auth_ack") {
		t.Fatalf("read auth_ack: err=%v message=%s", err, ack)
	}
	conn.SetReadDeadline(time.Time{})
	time.Sleep(100 * time.Millisecond)

	var runtimeID string
	if err := testPool.QueryRow(ctx, `SELECT id FROM agent_runtime WHERE workspace_id = $1 LIMIT 1`, testWorkspaceID).Scan(&runtimeID); err != nil {
		t.Fatalf("find integration runtime: %v", err)
	}
	resp := authRequest(t, http.MethodPost, "/api/agents?workspace_id="+testWorkspaceID, map[string]any{
		"name": "PRIVATE_WS_SENTINEL_NAME", "description": "PRIVATE_WS_SENTINEL_DESCRIPTION",
		"runtime_id": runtimeID, "runtime_mode": "cloud", "visibility": "private",
		"runtime_config": map[string]any{"gateway": map[string]any{"token": "PRIVATE_WS_SENTINEL_TOKEN"}},
	})
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("create private agent: status=%d body=%s", resp.StatusCode, body)
	}
	resp.Body.Close()

	var event struct {
		Type    string `json:"type"`
		Payload struct {
			AgentID string `json:"agent_id"`
			Status  string `json:"status"`
		} `json:"payload"`
	}
	created := false
	for i := 0; i < 3 && !created; i++ {
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read private agent event: %v", err)
		}
		for _, sentinel := range []string{"PRIVATE_WS_SENTINEL_NAME", "PRIVATE_WS_SENTINEL_DESCRIPTION", "PRIVATE_WS_SENTINEL_TOKEN"} {
			if strings.Contains(string(msg), sentinel) {
				t.Fatalf("private agent event exposed sentinel %q", sentinel)
			}
		}
		if err := json.Unmarshal(msg, &event); err != nil {
			t.Fatalf("parse private agent event: %v", err)
		}
		if strings.HasPrefix(event.Type, "agent:") && (event.Payload.AgentID == "" || event.Payload.Status == "") {
			t.Fatalf("expected opaque agent refresh event, got %s", msg)
		}
		created = event.Type == "agent:created"
	}
	if !created {
		t.Fatalf("expected agent:created refresh event, got type %q", event.Type)
	}
	resp = authRequest(t, http.MethodPut, "/api/agents/"+event.Payload.AgentID, map[string]any{"status": "idle"})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("update private agent status: status=%d body=%s", resp.StatusCode, body)
	}
	resp.Body.Close()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read private agent status event: %v", err)
	}
	if strings.Contains(string(msg), "PRIVATE_WS_SENTINEL_") {
		t.Fatalf("private agent status event exposed sentinel")
	}
	if err := json.Unmarshal(msg, &event); err != nil || event.Type != "agent:status" || event.Payload.AgentID == "" || event.Payload.Status == "" {
		t.Fatalf("expected live opaque agent:status event, got %s (err=%v)", msg, err)
	}
}
