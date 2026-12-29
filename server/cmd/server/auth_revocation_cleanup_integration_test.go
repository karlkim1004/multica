package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
)

func TestLogoutDeletesExpiredAuthTokenRevocations(t *testing.T) {
	expiredHash := auth.HashToken("expired-revocation-" + uuid.NewString())
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO auth_token_revocation (token_hash, expires_at)
		VALUES ($1, now() - interval '1 minute')
	`, expiredHash); err != nil {
		t.Fatalf("insert expired revocation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM auth_token_revocation WHERE token_hash = $1`, expiredHash)
	})

	token, err := generateTestJWT(testUserID, integrationTestEmail, integrationTestName)
	if err != nil {
		t.Fatalf("generate JWT: %v", err)
	}
	tokenHash := auth.HashToken(token)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM auth_token_revocation WHERE token_hash = $1`, tokenHash)
	})
	req, err := http.NewRequest(http.MethodPost, testServer.URL+"/auth/logout", nil)
	if err != nil {
		t.Fatalf("build logout request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("logout request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout status=%d, want 200", resp.StatusCode)
	}

	var exists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (SELECT 1 FROM auth_token_revocation WHERE token_hash = $1)
	`, expiredHash).Scan(&exists); err != nil {
		t.Fatalf("check expired revocation: %v", err)
	}
	if exists {
		t.Fatal("logout left an expired auth token revocation row behind")
	}
}
