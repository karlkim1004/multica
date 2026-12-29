package handler

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// hijackHook runs before as the connection is upgraded.
type hijackHook struct {
	http.ResponseWriter
	before func()
}

func (h hijackHook) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.before()
	return h.ResponseWriter.(http.Hijacker).Hijack()
}

func TestDaemonWebSocketAccessAtRegistration(t *testing.T) {
	ctx := context.Background()
	exec := func(q string, a ...any) {
		if _, err := testPool.Exec(ctx, q, a...); err != nil {
			t.Error(err)
		}
	}
	for i, tc := range []struct {
		name, kind, change string
		denied             bool
	}{
		{"jwt_ok", "jwt", "", false},
		{"pat_ok", "pat", "", false},
		{"daemon_token_ok", "mdt", "", false},
		{"jwt_logout", "jwt", "logout", true},
		{"pat_revoked", "pat", "pat", true},
		{"jwt_removed", "jwt", "remove", true},
		{"pat_removed", "pat", "remove", true},
		{"jwt_demoted_member", "jwt", "member", true},
		{"pat_demoted_general", "pat", "general_user", true},
		{"jwt_demoted_super", "jwt", "super_user", true},
		{"jwt_owner_to_admin", "jwt", "admin", false},
		{"daemon_token_deleted", "mdt", "mdt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := "daemon-ws-access-" + string(rune('a'+i))
			fx := setupRevocationFixture(t, slug, slug)
			var bearer, patID string
			switch tc.kind {
			case "mdt":
				bearer = "mdt_test_" + slug
			case "jwt":
				s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": fx.TargetUserID, "exp": time.Now().Add(time.Hour).Unix()}).SignedString(auth.JWTSecret())
				if err != nil {
					t.Fatal(err)
				}
				bearer = s
				t.Cleanup(func() { exec("DELETE FROM auth_token_revocation WHERE token_hash=$1", auth.HashToken(s)) })
			case "pat":
				s, err := auth.GeneratePATToken()
				if err != nil {
					t.Fatal(err)
				}
				p, err := testHandler.Queries.CreatePersonalAccessToken(ctx, db.CreatePersonalAccessTokenParams{UserID: parseUUID(fx.TargetUserID), Name: slug, TokenHash: auth.HashToken(s), TokenPrefix: s[:12]})
				if err != nil {
					t.Fatal(err)
				}
				bearer, patID = s, uuidToString(p.ID)
			}
			before := func() {
				switch tc.change {
				case "":
				case "logout":
					exec("INSERT INTO auth_token_revocation(token_hash,expires_at) VALUES($1, now()+interval '1 hour')", auth.HashToken(bearer))
				case "pat":
					exec("UPDATE personal_access_token SET revoked=TRUE WHERE id=$1", patID)
				case "remove":
					exec("DELETE FROM member WHERE id=$1", fx.MemberID)
				case "mdt":
					exec("DELETE FROM daemon_token WHERE token_hash=$1", fx.TokenHash)
				default:
					exec("UPDATE member SET role=$2 WHERE id=$1", fx.MemberID, tc.change)
				}
			}
			old := testHandler.DaemonHub
			hub := daemonws.NewHub()
			testHandler.DaemonHub = hub
			defer func() { testHandler.DaemonHub = old }()
			h := middleware.DaemonAuth(testHandler.Queries, nil, nil, nil)(http.HandlerFunc(testHandler.DaemonWebSocket))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(hijackHook{w, before}, r)
			}))
			defer srv.Close()
			attempts := 1
			if !tc.denied {
				attempts = 2 // connect, then reconnect
			}
			for n := 0; n < attempts; n++ {
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/?runtime_ids="+fx.RuntimeID, http.Header{"Authorization": {"Bearer " + bearer}})
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				if tc.denied {
					_, _, err := conn.ReadMessage()
					ne, timeout := err.(net.Error)
					if err == nil || (timeout && ne.Timeout()) {
						t.Errorf("connection left open: %v", err)
					}
					if c := hub.RuntimeConnectionCount(fx.RuntimeID) + hub.WorkspaceConnectionCount(fx.WorkspaceID); c != 0 {
						t.Errorf("hub retained %d entries", c)
					}
				} else {
					deadline := time.Now().Add(5 * time.Second)
					for hub.RuntimeConnectionCount(fx.RuntimeID) == 0 && time.Now().Before(deadline) {
						time.Sleep(time.Millisecond)
					}
					hub.NotifyTaskAvailable(fx.RuntimeID, "task")
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Errorf("allowed connection %d lost wakeup: %v", n, err)
					}
				}
				conn.Close()
				deadline := time.Now().Add(5 * time.Second)
				for hub.RuntimeConnectionCount(fx.RuntimeID) != 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
}
