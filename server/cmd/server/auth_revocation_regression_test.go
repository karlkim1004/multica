package main

// Regression coverage for revoked credentials and connection shutdown paths.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func logoutForRegressionTest(t *testing.T, tok string) {
	t.Helper()
	code, body := gateCall(t, tok, "POST", "/auth/logout", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("logout=%d body=%.200s, want 200", code, body)
	}
}

// Revoked JWTs must be rejected by every daemon API and socket entry point.
func TestRevokedJWTRejectedOnDaemonSurfaces(t *testing.T) {
	f := newDaemonGateFixture(t)
	uid, tok := gateUser(t, "admin")
	_ = uid
	wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/api/daemon/ws?runtime_ids=" + f.runtimeID
	open, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + tok}})
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	logoutForRegressionTest(t, tok)
	c, _ := gateCall(t, tok, "GET", "/api/me", nil, nil)
	if c != http.StatusUnauthorized {
		t.Fatalf("after logout /api/me=%d, want 401", c)
	}
	c, b := gateCall(t, tok, "GET", "/api/daemon/workspaces/"+testWorkspaceID+"/repos", nil, nil)
	if c != http.StatusUnauthorized {
		t.Fatalf("after logout daemon repos=%d body=%.120s, want 401", c, b)
	}
	c, b = gateCall(t, tok, "POST", "/api/daemon/runtimes/"+f.runtimeID+"/tasks/claim", map[string]any{}, nil)
	if c != http.StatusUnauthorized {
		t.Fatalf("after logout daemon claim=%d body=%.200s, want 401", c, b)
	}
	again, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + tok}})
	if err == nil {
		again.Close()
		t.Fatal("new daemon websocket connected with revoked JWT")
	} else {
		if resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("new daemon WS response=%v error=%v, want 401", resp, err)
		}
	}
	expectWebSocketClosed(t, open, time.Now())
}

// JWT signature encodings with unused low bits changed must remain revoked.
func TestRevokedJWTSignatureVariantsRejected(t *testing.T) {
	_, tok := gateUser(t, "member")
	logoutForRegressionTest(t, tok)
	c, _ := gateCall(t, tok, "GET", "/api/me", nil, nil)
	if c != http.StatusUnauthorized {
		t.Fatalf("original JWT after logout=%d, want 401", c)
	}
	const abc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	i := strings.IndexByte(abc, tok[len(tok)-1])
	for d := 0; d < 4; d++ {
		n := i&^3 | d
		if n == i {
			continue
		}
		v := tok[:len(tok)-1] + string(abc[n])
		c, _ := gateCall(t, v, "GET", "/api/me", nil, nil)
		if c != http.StatusUnauthorized {
			t.Fatalf("signature variant %d /api/me=%d, want 401", d, c)
		}
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(testServer.URL, "http")+"/ws?workspace_id="+testWorkspaceID, http.Header{"Cookie": {"multica_auth=" + v}})
		if err == nil {
			ws.Close()
			t.Fatalf("signature variant %d connected to /ws", d)
		}
	}
}

// Removing a member or leaving a workspace closes that users daemon socket.
func TestMemberRemovalAndLeaveCloseDaemonConnections(t *testing.T) {
	for _, mode := range []string{"delete", "leave"} {
		f := newDaemonGateFixture(t)
		uid, tok := gateUser(t, "admin")
		mid := gateScan(t, `SELECT id FROM member WHERE user_id=$1 AND workspace_id=$2`, uid, testWorkspaceID)
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(testServer.URL, "http")+"/api/daemon/ws?runtime_ids="+f.runtimeID, http.Header{"Authorization": {"Bearer " + tok}})
		if err != nil {
			t.Fatal(err)
		}
		var code int
		if mode == "delete" {
			r := authRequest(t, "DELETE", "/api/workspaces/"+testWorkspaceID+"/members/"+mid, nil)
			code = r.StatusCode
			r.Body.Close()
		} else {
			code, _ = gateCall(t, tok, "POST", "/api/workspaces/"+testWorkspaceID+"/leave", nil, nil)
		}
		if code != http.StatusNoContent {
			t.Fatalf("%s status=%d, want 204", mode, code)
		}
		expectWebSocketClosed(t, ws, time.Now())
		ws.Close()
	}
}

// Revoking a PAT closes the regular WebSocket authenticated by that PAT.
func TestRevokingPATClosesAuthenticatedWebSocket(t *testing.T) {
	_, tok := gateUser(t, "member")
	c, b := gateCall(t, tok, "POST", "/api/tokens", map[string]any{"name": "regression"}, nil)
	if c != http.StatusCreated {
		t.Fatalf("create PAT=%d, want 201", c)
	}
	pat := jsonField(b, "token")
	id := jsonField(b, "id")
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(testServer.URL, "http")+"/ws?workspace_id="+testWorkspaceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.WriteJSON(map[string]any{"type": "auth", "payload": map[string]string{"token": pat}})
	_, ack, err := ws.ReadMessage()
	if err != nil || !strings.Contains(string(ack), `"type":"auth_ack"`) {
		t.Fatalf("PAT WS auth ack=%s error=%v", ack, err)
	}
	c, _ = gateCall(t, tok, "DELETE", "/api/tokens/"+id, nil, nil)
	if c != http.StatusNoContent {
		t.Fatalf("revoke PAT=%d, want 204", c)
	}
	c, _ = gateCall(t, pat, "GET", "/api/me", nil, nil)
	if c != http.StatusUnauthorized {
		t.Fatalf("revoked PAT /api/me=%d, want 401", c)
	}
	expectWebSocketClosed(t, ws, time.Now())
}

// Control: valid credentials remain connected until explicitly revoked.
func TestWebSocketFirstMessageAuthControl(t *testing.T) {
	_, tok := gateUser(t, "member")
	_, b := gateCall(t, tok, "POST", "/api/tokens", map[string]any{"name": "ctl"}, nil)
	for label, cred := range map[string]string{"pat": jsonField(b, "token"), "jwt": tok} {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(testServer.URL, "http")+"/ws?workspace_id="+testWorkspaceID, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = ws.WriteJSON(map[string]any{"type": "auth", "payload": map[string]string{"token": cred}})
		_, ack, err := ws.ReadMessage()
		if err != nil || !strings.Contains(string(ack), `"type":"auth_ack"`) {
			t.Fatalf("%s auth ack=%s error=%v", label, ack, err)
		}
		expectWebSocketStillOpen(t, ws)
		ws.Close()
	}
}

// First-message authentication rejects whitespace-mutated JWTs explicitly.
func TestWebSocketFirstMessageRejectsNewlineTokenVariants(t *testing.T) {
	_, tok := gateUser(t, "member")
	logoutForRegressionTest(t, tok)
	for label, v := range map[string]string{"original": tok, "lf": tok + "\n", "crlf": tok + "\r\n", "mid-lf": tok[:len(tok)-5] + "\n" + tok[len(tok)-5:]} {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(testServer.URL, "http")+"/ws?workspace_id="+testWorkspaceID, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = ws.WriteJSON(map[string]any{"type": "auth", "payload": map[string]string{"token": v}})
		_ = ws.SetReadDeadline(time.Now().Add(time.Second))
		_, ack, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("%s variant did not return explicit auth error: %v", label, err)
		}
		if strings.Contains(string(ack), `"type":"auth_ack"`) || !strings.Contains(string(ack), "invalid token") {
			t.Fatalf("%s variant reply=%s, want invalid-token frame", label, ack)
		}
		ws.Close()
	}
}

// Record the PAT revoke response and matching WebSocket close latency.
func TestRevokingPATClosesExactSocketAndRecordsTiming(t *testing.T) {
	_, tok := gateUser(t, "member")
	_, b := gateCall(t, tok, "POST", "/api/tokens", map[string]any{"name": "timing"}, nil)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(testServer.URL, "http")+"/ws?workspace_id="+testWorkspaceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.WriteJSON(map[string]any{"type": "auth", "payload": map[string]string{"token": jsonField(b, "token")}})
	_, _, _ = ws.ReadMessage()
	other := connectRevocationWS(t, tok, testWorkspaceID)
	defer other.Close()
	time.Sleep(50 * time.Millisecond)
	started := time.Now()
	c, _ := gateCall(t, tok, "DELETE", "/api/tokens/"+jsonField(b, "id"), nil, nil)
	resp := time.Since(started)
	if c != http.StatusNoContent {
		t.Fatalf("revoke PAT=%d, want 204", c)
	}
	closeElapsed := expectWebSocketClosed(t, ws, started)
	t.Logf("TIMING revoke=%d resp=%s close=%s", c, resp, closeElapsed)
	expectWebSocketStillOpen(t, other)
}

func jsonField(b, k string) string {
	m := map[string]any{}
	_ = json.Unmarshal([]byte(b), &m)
	s, _ := m[k].(string)
	return s
}
