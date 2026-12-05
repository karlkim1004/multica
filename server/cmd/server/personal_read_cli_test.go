package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
)

func TestPersonalReadCLI(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "multica")
	build := exec.Command("go", "build", "-o", binary, "../multica")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, out)
	}
	ctx := context.Background()
	a, b := uuid.NewString(), uuid.NewString()
	x, y := uuid.NewString(), uuid.NewString()
	execSQL := func(q string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`INSERT INTO "user"(id,name,email) VALUES($1,'fixture A','personal-read-a@example.invalid'),($2,'fixture B','personal-read-b@example.invalid')`, a, b)
	t.Cleanup(func() { execSQL(`DELETE FROM "user" WHERE id IN ($1,$2)`, a, b) })
	execSQL(`INSERT INTO workspace(id,name,slug) VALUES($1,'fixture X','personal-read-x'),($2,'fixture Y','personal-read-y')`, x, y)
	t.Cleanup(func() { execSQL(`DELETE FROM workspace WHERE id IN ($1,$2)`, x, y) })
	execSQL(`INSERT INTO member(workspace_id,user_id,role) VALUES($1,$2,'owner'),($3,$2,'owner'),($1,$4,'owner')`, x, b, y, a)
	for i, row := range []struct {
		ws, u, title string
		archived     bool
	}{{x, a, "A notification", false}, {x, b, "B notification", false}, {y, b, "Y notification", false}, {x, a, "archived", true}} {
		execSQL(`INSERT INTO inbox_item(workspace_id,recipient_id,recipient_type,type,title,archived,body,details) VALUES($1,$2,'member','mention',$3,$4,'fixture body','{"comment_id":"fixture"}')`, row.ws, row.u, row.title, row.archived)
		if i < 3 {
			execSQL(`INSERT INTO issue(workspace_id,title,description,assignee_type,assignee_id,creator_type,creator_id,number) VALUES($1,$2,'fixture description','member',$3,'member',$3,$4)`, row.ws, row.title, row.u, i+1)
		}
	}
	makePAT := func(user string) string {
		t.Helper()
		token, err := auth.GeneratePATToken()
		if err != nil {
			t.Fatal(err)
		}
		execSQL(`INSERT INTO personal_access_token(user_id,name,token_hash,token_prefix) VALUES($1,'isolated fixture',$2,$3)`, user, auth.HashToken(token), token[:8])
		return token
	}
	tokenA, tokenB := makePAT(a), makePAT(b)
	home := t.TempDir()
	run := func(token, ws string, args ...string) ([]byte, error) {
		cmd := exec.Command(binary, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "MULTICA_SERVER_URL=" + testServer.URL, "MULTICA_TOKEN=" + token, "MULTICA_WORKSPACE_ID=" + ws}
		return cmd.Output()
	}
	for _, tc := range []struct{ name, token, ws, user, title string }{{"A", tokenA, x, a, "A notification"}, {"B", tokenB, x, b, "B notification"}, {"B-other-workspace", tokenB, y, b, "Y notification"}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, args := range [][]string{{"user", "identity"}, {"inbox", "list"}, {"issue", "mine"}} {
				out, err := run(tc.token, tc.ws, args...)
				if err != nil {
					t.Fatalf("%v: %v", args, err)
				}
				if strings.Contains(string(out), "excluded") || strings.Contains(string(out), "@") {
					t.Fatal("unexpected unallowlisted data")
				}
				if args[0] == "user" {
					var v map[string]any
					if json.Unmarshal(out, &v) != nil || v["id"] != tc.user || len(v) != 2 {
						t.Fatal("identity mismatch")
					}
				} else if args[0] == "inbox" {
					var v []map[string]any
					if json.Unmarshal(out, &v) != nil || len(v) != 1 || v[0]["title"] != tc.title || v[0]["recipient_id"] != tc.user || v[0]["body"] != "fixture body" || len(v[0]) != 16 {
						t.Fatalf("inbox scope/allowlist mismatch: %s", out)
					}
				} else {
					var v struct {
						Issues []map[string]any `json:"issues"`
						Total  int              `json:"total"`
					}
					if json.Unmarshal(out, &v) != nil || len(v.Issues) != 1 || v.Total != 1 || v.Issues[0]["title"] != tc.title || v.Issues[0]["assignee_id"] != tc.user || v.Issues[0]["description"] != "fixture description" || len(v.Issues[0]) != 10 {
						t.Fatalf("issue scope/allowlist mismatch: %s", out)
					}
				}
			}
		})
	}
	assertFailure := func(token, ws string, code int, args ...string) {
		t.Helper()
		out, err := run(token, ws, args...)
		e, ok := err.(*exec.ExitError)
		if !ok || e.ExitCode() != code || len(out) != 0 {
			t.Fatalf("expected exit %d and empty stdout: %v", code, args)
		}
	}
	for _, args := range [][]string{{"inbox", "list"}, {"issue", "mine"}} {
		assertFailure(tokenA, y, 4, args...)
		assertFailure("invalid-fixture-token", x, 3, args...)
	}
	execSQL(`UPDATE member SET role='general_user' WHERE workspace_id=$1 AND user_id=$2`, y, b)
	for _, args := range [][]string{{"inbox", "list"}, {"issue", "mine"}} {
		assertFailure(tokenB, y, 3, args...)
	}
	execSQL(`UPDATE member SET role='owner' WHERE workspace_id=$1 AND user_id=$2`, y, b)
	execSQL(`DELETE FROM inbox_item WHERE workspace_id=$1 AND recipient_id=$2`, y, b)
	execSQL(`DELETE FROM issue WHERE workspace_id=$1 AND assignee_id=$2`, y, b)
	out, err := run(tokenB, y, "inbox", "list")
	if err != nil || strings.TrimSpace(string(out)) != "[]" {
		t.Fatalf("empty inbox: %s %v", out, err)
	}
	out, err = run(tokenB, y, "issue", "mine")
	if err != nil || !strings.Contains(string(out), `"issues": []`) {
		t.Fatalf("empty issues: %s %v", out, err)
	}
	var count int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE workspace_id=$1 AND read=true`, x).Scan(&count); err != nil || count != 0 {
		t.Fatalf("read state changed: %d %v", count, err)
	}
}
