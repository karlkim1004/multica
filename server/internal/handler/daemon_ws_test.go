package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestDaemonWebSocketAuthorization(t *testing.T) {
	ctx := context.Background()
	fx := setupRevocationFixture(t, "daemon-ws-authorization", "daemon-ws-auth-test")
	expires := time.Now().Add(time.Hour)
	validJWT, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": fx.TargetUserID,
		"exp": expires.Unix(),
	}).SignedString(auth.JWTSecret())
	if err != nil {
		t.Fatal(err)
	}

	validPAT, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	_, err = testHandler.Queries.CreatePersonalAccessToken(ctx, db.CreatePersonalAccessTokenParams{
		UserID:      parseUUID(fx.TargetUserID),
		Name:        "daemon-ws-auth-test",
		TokenHash:   auth.HashToken(validPAT),
		TokenPrefix: validPAT[:12],
	})
	if err != nil {
		t.Fatal(err)
	}

	revokedJWT := auth.HashToken(validJWT + "-fixture")
	if err := testHandler.Queries.RevokeAuthToken(ctx, db.RevokeAuthTokenParams{
		TokenHash: revokedJWT,
		ExpiresAt: pgtype.Timestamptz{Time: expires, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, "DELETE FROM auth_token_revocation WHERE token_hash = $1", revokedJWT)
	})

	revokedPAT, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	pat, err := testHandler.Queries.CreatePersonalAccessToken(ctx, db.CreatePersonalAccessTokenParams{
		UserID:      parseUUID(fx.TargetUserID),
		Name:        "daemon-ws-revoked-test",
		TokenHash:   auth.HashToken(revokedPAT),
		TokenPrefix: revokedPAT[:12],
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.Queries.RevokePersonalAccessToken(ctx, db.RevokePersonalAccessTokenParams{
		ID: pat.ID, UserID: pat.UserID,
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		bearer    string
		hash      string
		memberSQL string
		want      bool
	}{
		{name: "active daemon token", bearer: "mdt_test_daemon-ws-authorization", hash: fx.TokenHash, want: true},
		{name: "active session", bearer: validJWT, hash: auth.HashToken(validJWT), want: true},
		{name: "logout", bearer: validJWT, hash: revokedJWT},
		{name: "active PAT", bearer: validPAT, hash: auth.HashToken(validPAT), want: true},
		{name: "revoked PAT", bearer: validPAT, hash: auth.HashToken(revokedPAT)},
		{name: "demoted", bearer: validJWT, hash: auth.HashToken(validJWT), memberSQL: "UPDATE member SET role = 'member' WHERE id = $1"},
		{name: "removed", bearer: validJWT, hash: auth.HashToken(validJWT), memberSQL: "DELETE FROM member WHERE id = $1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.memberSQL != "" {
				if _, err := testPool.Exec(ctx, tc.memberSQL, fx.MemberID); err != nil {
					t.Fatal(err)
				}
			}
			req := httptest.NewRequest(http.MethodGet, "/api/daemon/ws", nil)
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
			w := httptest.NewRecorder()
			middleware.DaemonAuth(testHandler.Queries, nil, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got := testHandler.daemonWebSocketAuthorized(r, daemonws.ClientIdentity{
					DaemonID:       middleware.DaemonIDFromContext(r.Context()),
					UserID:         requestUserID(r),
					WorkspaceIDs:   []string{fx.WorkspaceID},
					CredentialHash: tc.hash,
				})
				if got != tc.want {
					t.Errorf("authorized = %t, want %t", got, tc.want)
				}
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("fixture authentication: %d %s", w.Code, w.Body.String())
			}
		})
	}
}
