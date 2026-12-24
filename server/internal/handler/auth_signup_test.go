package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

type googleOAuthRoundTripper struct{}

func (googleOAuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Host + req.URL.Path {
	case "oauth2.googleapis.com/token":
		body = `{"access_token":"synthetic-access","id_token":"synthetic-id"}`
	case "www.googleapis.com/oauth2/v2/userinfo":
		body = `{"email":"synthetic@example.test","name":"synthetic"}`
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
