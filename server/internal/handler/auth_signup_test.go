package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func newTestHandler(cfg Config) *Handler {
	return &Handler{
		cfg: cfg,
	}
}

func TestSignupGating(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		email   string
		isNew   bool
		wantErr bool
	}{
		{"allow_signup_true_new", Config{AllowSignup: true}, "a@x.com", true, false},
		{"allow_signup_false_new", Config{AllowSignup: false}, "a@x.com", true, true},
		{"allow_signup_false_existing", Config{AllowSignup: false}, "a@x.com", false, false},
		{"domain_allowlist_match", Config{AllowSignup: false, AllowedEmailDomains: []string{"company.com"}}, "user@company.com", true, false},
		{"domain_allowlist_mismatch", Config{AllowSignup: false, AllowedEmailDomains: []string{"company.com"}}, "user@other.com", true, true},
		{"email_allowlist_match", Config{AllowSignup: false, AllowedEmails: []string{"boss@x.com"}}, "boss@x.com", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(tt.cfg)
			err := h.checkSignupAllowed(tt.email, tt.isNew)
			if (err != nil) != tt.wantErr {
				t.Fatalf("got err=%v wantErr=%v", err, tt.wantErr)
			}
		})
	}
}

type mockDB struct {
	db.DBTX
	getUserErr error
	execCount  int
}

func (m *mockDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	return &mockRow{err: m.getUserErr}
}

func (m *mockDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	m.execCount++
	return pgconn.NewCommandTag("INSERT 1"), nil
}

type mockRow struct {
	pgx.Row
	err error
}

func (m *mockRow) Scan(dest ...interface{}) error {
	if m.err == nil && len(dest) >= 3 {
		id, _ := uuid.Parse("00000000-0000-4000-8000-000000000001")
		if v, ok := dest[0].(*pgtype.UUID); ok {
			v.Bytes, v.Valid = id, true
		}
		if v, ok := dest[1].(*string); ok {
			*v = "synthetic"
		}
		if v, ok := dest[2].(*string); ok {
			*v = "synthetic@example.test"
		}
	}
	return m.err
}

type googleOAuthRoundTripper struct{ email string }

func (rt googleOAuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Host + req.URL.Path {
	case "oauth2.googleapis.com/token":
		body = `{"access_token":"synthetic-access","id_token":"synthetic-id"}`
	case "www.googleapis.com/oauth2/v2/userinfo":
		email := rt.email
		if email == "" {
			email = "synthetic@example.test"
		}
		encoded, err := json.Marshal(googleUserInfo{Email: email})
		if err != nil {
			return nil, err
		}
		body = string(encoded)
	default:
		return nil, fmt.Errorf("unexpected OAuth request: %s", req.URL.Host+req.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestGoogleLoginUsesPrecreatedIdentityAndRejectsUnlistedIdentity(t *testing.T) {
	t.Setenv("GOOGLE_CLIENT_ID", "synthetic-client")
	t.Setenv("GOOGLE_CLIENT_SECRET", "synthetic-secret")
	t.Setenv("JWT_SECRET", "synthetic-jwt-secret-for-test-only")
	previousClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: googleOAuthRoundTripper{}}
	t.Cleanup(func() { http.DefaultClient = previousClient })

	for _, tc := range []struct {
		name       string
		getUserErr error
		wantStatus int
		wantEmail  string
		wantID     string
	}{
		{name: "precreated user", wantStatus: http.StatusOK, wantEmail: "synthetic@example.test", wantID: "00000000-0000-4000-8000-000000000001"},
		{name: "unlisted new user", getUserErr: pgx.ErrNoRows, wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &mockDB{getUserErr: tc.getUserErr}
			h := newTestHandler(Config{AllowSignup: false})
			h.Queries = db.New(store)
			body, _ := json.Marshal(GoogleLoginRequest{Code: "synthetic-code", RedirectURI: "http://localhost/callback"})
			req := httptest.NewRequest(http.MethodPost, "/auth/google", strings.NewReader(string(body)))
			res := httptest.NewRecorder()
			h.GoogleLogin(res, req)
			if res.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", res.Code, tc.wantStatus, res.Body.String())
			}
			if tc.wantEmail != "" && !strings.Contains(res.Body.String(), `"email":"`+tc.wantEmail+`"`) {
				t.Fatalf("response did not return precreated identity: %s", res.Body.String())
			}
			if tc.wantID != "" && !strings.Contains(res.Body.String(), `"id":"`+tc.wantID+`"`) {
				t.Fatalf("response did not retain precreated user ID: %s", res.Body.String())
			}
			if store.execCount != 0 {
				t.Fatalf("Google login created a user unexpectedly: Exec called %d times", store.execCount)
			}
		})
	}
}

func TestGoogleLoginAfterCutoverSeedKeepsImportedHistoryOwner(t *testing.T) {
	if testPool == nil {
		t.Skip("DATABASE_URL is not configured")
	}
	ctx := context.Background()
	email := "cutover-" + uuid.NewString() + "@example.test"
	var userID, issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO "user" (name, email) VALUES ('Cutover Fixture', $1) RETURNING id::text
	`, email).Scan(&userID); err != nil {
		t.Fatalf("seed precreated user: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, testWorkspaceID, userID); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, status, priority, creator_type, creator_id)
		VALUES ($1, $2, 'done', 'low', 'member', $3) RETURNING id::text
	`, testWorkspaceID, "Synthetic imported cutover history", userID).Scan(&issueID); err != nil {
		t.Fatalf("seed imported issue: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
		VALUES ($1, $2, 'member', $3, 'Synthetic imported comment', 'comment')
	`, issueID, testWorkspaceID, userID); err != nil {
		t.Fatalf("seed imported comment: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM member WHERE user_id = $1`, userID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, userID)
	})

	t.Setenv("GOOGLE_CLIENT_ID", "synthetic-client")
	t.Setenv("GOOGLE_CLIENT_SECRET", "synthetic-secret")
	t.Setenv("JWT_SECRET", "synthetic-jwt-secret-for-test-only")
	previousClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: googleOAuthRoundTripper{email: email}}
	t.Cleanup(func() { http.DefaultClient = previousClient })

	h := newTestHandler(Config{AllowSignup: false})
	h.Queries = db.New(testPool)
	body, err := json.Marshal(GoogleLoginRequest{Code: "synthetic-code", RedirectURI: "http://localhost/callback"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/auth/google", strings.NewReader(string(body)))
	res := httptest.NewRecorder()
	h.GoogleLogin(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("precreated Google login status = %d, want %d: %s", res.Code, http.StatusOK, res.Body.String())
	}
	var login LoginResponse
	if err := json.NewDecoder(res.Body).Decode(&login); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if login.User.ID != userID || login.User.Email != email {
		t.Fatalf("login returned identity %s/%s, want precreated identity %s/%s", login.User.ID, login.User.Email, userID, email)
	}
	var users, memberships, issues, comments int
	if err := testPool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM "user" WHERE email = $1),
		       (SELECT count(*) FROM member WHERE user_id = $2),
		       (SELECT count(*) FROM issue WHERE id = $3 AND creator_id = $2),
		       (SELECT count(*) FROM comment WHERE issue_id = $3 AND author_id = $2)
	`, email, userID, issueID).Scan(&users, &memberships, &issues, &comments); err != nil {
		t.Fatalf("verify account/history rows: %v", err)
	}
	if users != 1 || memberships != 1 || issues != 1 || comments != 1 {
		t.Fatalf("cutover rows after Google login = users:%d members:%d issues:%d comments:%d, want 1 each", users, memberships, issues, comments)
	}
}

func TestGoogleLoginAfterAccountsScriptAndHistoryImport(t *testing.T) {
	if testPool == nil {
		t.Skip("DATABASE_URL is not configured")
	}
	emails := strings.Split(strings.ToLower(os.Getenv("NEX4406_E2E_EMAILS")), ",")
	if len(emails) == 1 && emails[0] == "" {
		if email := strings.ToLower(os.Getenv("NEX4406_E2E_EMAIL")); email != "" {
			emails = []string{email}
		}
	}
	workspaceID := os.Getenv("NEX4406_E2E_WORKSPACE_ID")
	if len(emails) == 0 || workspaceID == "" {
		t.Skip("NEX4406_E2E_EMAILS and NEX4406_E2E_WORKSPACE_ID are required for the cutover rehearsal")
	}
	ctx := context.Background()
	for _, email := range emails {
		email = strings.TrimSpace(email)
		var userID, issueID string
		if err := testPool.QueryRow(ctx, `
		SELECT u.id::text FROM "user" u JOIN member m ON m.user_id = u.id
		WHERE lower(u.email) = $1 AND m.workspace_id = $2
		`, email, workspaceID).Scan(&userID); err != nil {
			t.Fatalf("find identity created by accounts.sh: %v", err)
		}
		if err := testPool.QueryRow(ctx, `
		SELECT id::text FROM issue
		WHERE workspace_id = $1 AND creator_type = 'member' AND creator_id = $2
		  AND title LIKE 'NEX4406 synthetic imported history%'
		ORDER BY created_at DESC LIMIT 1
		`, workspaceID, userID).Scan(&issueID); err != nil {
			t.Fatalf("find history imported for precreated identity: %v", err)
		}
		var beforeUsers, beforeMembers, beforeIssues, beforeComments int
		if err := testPool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM "user" WHERE lower(email) = $1),
		       (SELECT count(*) FROM member WHERE user_id = $2 AND workspace_id = $3),
		       (SELECT count(*) FROM issue WHERE id = $4 AND creator_id = $2),
		       (SELECT count(*) FROM comment WHERE issue_id = $4 AND author_id = $2)
		`, email, userID, workspaceID, issueID).Scan(&beforeUsers, &beforeMembers, &beforeIssues, &beforeComments); err != nil {
			t.Fatalf("count imported identity/history before login: %v", err)
		}
		if beforeUsers != 1 || beforeMembers != 1 || beforeIssues != 1 || beforeComments != 1 {
			t.Fatalf("before login rows = users:%d members:%d issues:%d comments:%d, want 1 each", beforeUsers, beforeMembers, beforeIssues, beforeComments)
		}

		t.Setenv("GOOGLE_CLIENT_ID", "synthetic-client")
		t.Setenv("GOOGLE_CLIENT_SECRET", "synthetic-secret")
		t.Setenv("JWT_SECRET", "synthetic-jwt-secret-for-test-only")
		previousClient := http.DefaultClient
		http.DefaultClient = &http.Client{Transport: googleOAuthRoundTripper{email: email}}
		h := newTestHandler(Config{AllowSignup: false})
		h.Queries = db.New(testPool)
		body, err := json.Marshal(GoogleLoginRequest{Code: "synthetic-code", RedirectURI: "http://localhost/callback"})
		if err != nil {
			http.DefaultClient = previousClient
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/auth/google", strings.NewReader(string(body)))
		res := httptest.NewRecorder()
		h.GoogleLogin(res, req)
		http.DefaultClient = previousClient
		if res.Code != http.StatusOK {
			t.Fatalf("precreated Google login status = %d, want %d: %s", res.Code, http.StatusOK, res.Body.String())
		}
		var login LoginResponse
		if err := json.NewDecoder(res.Body).Decode(&login); err != nil {
			t.Fatalf("decode login response: %v", err)
		}
		if login.User.ID != userID || strings.ToLower(login.User.Email) != email {
			t.Fatalf("login returned a different precreated identity")
		}
		var afterUsers, afterMembers, afterIssues, afterComments int
		if err := testPool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM "user" WHERE lower(email) = $1),
		       (SELECT count(*) FROM member WHERE user_id = $2 AND workspace_id = $3),
		       (SELECT count(*) FROM issue WHERE id = $4 AND creator_id = $2),
		       (SELECT count(*) FROM comment WHERE issue_id = $4 AND author_id = $2)
		`, email, userID, workspaceID, issueID).Scan(&afterUsers, &afterMembers, &afterIssues, &afterComments); err != nil {
			t.Fatalf("count imported identity/history after login: %v", err)
		}
		if afterUsers != beforeUsers || afterMembers != beforeMembers || afterIssues != beforeIssues || afterComments != beforeComments {
			t.Fatalf("after login rows = users:%d members:%d issues:%d comments:%d; before=%d/%d/%d/%d",
				afterUsers, afterMembers, afterIssues, afterComments, beforeUsers, beforeMembers, beforeIssues, beforeComments)
		}
	}
}

func TestFindOrCreateUserGating(t *testing.T) {
	t.Run("new_user_blocked", func(t *testing.T) {
		cfg := Config{AllowSignup: false}
		h := newTestHandler(cfg)
		h.Queries = db.New(&mockDB{getUserErr: pgx.ErrNoRows})

		_, isNew, err := h.findOrCreateUser(context.Background(), "new@blocked.com")
		if err == nil {
			t.Fatal("expected error for new user when signup disabled")
		}
		if isNew {
			t.Fatal("isNew should be false when signup is blocked")
		}
		if !strings.Contains(err.Error(), "registration is disabled") {
			t.Fatalf("expected registration disabled error, got %v", err)
		}
	})

	t.Run("existing_user_allowed", func(t *testing.T) {
		cfg := Config{AllowSignup: false}
		h := newTestHandler(cfg)
		// mockDB returns nil error for Scan, simulating user found
		h.Queries = db.New(&mockDB{getUserErr: nil})

		_, isNew, err := h.findOrCreateUser(context.Background(), "existing@test.com")
		if err != nil {
			t.Fatalf("expected no error for existing user, got %v", err)
		}
		if isNew {
			t.Fatal("existing user should not be flagged as new")
		}
	})

	t.Run("whitelisted_user_allowed", func(t *testing.T) {
		cfg := Config{AllowSignup: false, AllowedEmails: []string{"whitelisted@test.com"}}
		h := newTestHandler(cfg)
		h.Queries = db.New(&mockDB{getUserErr: pgx.ErrNoRows})

		// This will pass checkSignupAllowed and move to CreateUser.
		// Our mockDB Exec returns success, but Queries.CreateUser might expect QueryRow for RETURNING id.
		// Let's see if it works.
		_, _, err := h.findOrCreateUser(context.Background(), "whitelisted@test.com")
		if err != nil && strings.Contains(err.Error(), "registration is disabled") {
			t.Fatalf("expected whitelisted user to pass signup check, but got %v", err)
		}
	})
}
