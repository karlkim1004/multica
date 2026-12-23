package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEditCommentTriggers(t *testing.T) {
	agentID := getAgentID(t)
	issueID := createIssue(t, "Edit comment triggers integration test")
	t.Cleanup(func() {
		clearTasks(t, issueID)
		resp := authRequest(t, "DELETE", "/api/issues/"+issueID, nil)
		resp.Body.Close()
	})

	t.Run("edit adds agent mention enqueues task", func(t *testing.T) {
		clearTasks(t, issueID)
		commentID := postComment(t, issueID, "plain comment no mentions", nil)
		clearTasks(t, issueID)

		newContent := fmt.Sprintf("[@Agent](mention://agent/%s) please review", agentID)
		resp := authRequest(t, "PUT", "/api/comments/"+commentID, map[string]any{
			"content": newContent,
		})
		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("UpdateComment: expected 200, got %d: %s", resp.StatusCode, body)
		}
		resp.Body.Close()

		if n := countPendingTasks(t, issueID); n != 1 {
			t.Errorf("expected 1 pending task after adding agent mention via edit, got %d", n)
		}
	})

	t.Run("edit removes agent mention cancels task", func(t *testing.T) {
		clearTasks(t, issueID)
		content := fmt.Sprintf("[@Agent](mention://agent/%s) fix this", agentID)
		commentID := postComment(t, issueID, content, nil)

		if n := countPendingTasks(t, issueID); n != 1 {
			t.Fatalf("expected 1 pending task from initial mention, got %d", n)
		}

		resp := authRequest(t, "PUT", "/api/comments/"+commentID, map[string]any{
			"content": "removed the mention, nevermind",
		})
		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("UpdateComment: expected 200, got %d: %s", resp.StatusCode, body)
		}
		resp.Body.Close()

		if n := countPendingTasks(t, issueID); n != 0 {
			t.Errorf("expected 0 pending tasks after removing mention via edit, got %d", n)
		}
	})

	t.Run("edit changes content but keeps same mention re-triggers", func(t *testing.T) {
		clearTasks(t, issueID)
		content := fmt.Sprintf("[@Agent](mention://agent/%s) fix bug A", agentID)
		commentID := postComment(t, issueID, content, nil)

		if n := countPendingTasks(t, issueID); n != 1 {
			t.Fatalf("expected 1 pending task from initial mention, got %d", n)
		}

		clearTasks(t, issueID)

		newContent := fmt.Sprintf("[@Agent](mention://agent/%s) actually fix bug B instead", agentID)
		resp := authRequest(t, "PUT", "/api/comments/"+commentID, map[string]any{
			"content": newContent,
		})
		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("UpdateComment: expected 200, got %d: %s", resp.StatusCode, body)
		}
		resp.Body.Close()

		if n := countPendingTasks(t, issueID); n != 1 {
			t.Errorf("expected 1 pending task after content change re-trigger, got %d", n)
		}
	})

	t.Run("edit on agent-assigned issue cancels and re-triggers assignee task", func(t *testing.T) {
		assignedIssue := createIssueAssignedToAgent(t, "Edit assignee trigger test", agentID)
		t.Cleanup(func() {
			clearTasks(t, assignedIssue)
			resp := authRequest(t, "DELETE", "/api/issues/"+assignedIssue, nil)
			resp.Body.Close()
		})
		clearTasks(t, assignedIssue)

		commentID := postComment(t, assignedIssue, "fix the login page", nil)
		if n := countPendingTasks(t, assignedIssue); n != 1 {
			t.Fatalf("expected 1 pending task from on_comment trigger, got %d", n)
		}

		clearTasks(t, assignedIssue)

		resp := authRequest(t, "PUT", "/api/comments/"+commentID, map[string]any{
			"content": "actually fix the signup page instead",
		})
		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("UpdateComment: expected 200, got %d: %s", resp.StatusCode, body)
		}
		resp.Body.Close()

		if n := countPendingTasks(t, assignedIssue); n != 1 {
			t.Errorf("expected 1 pending task after edit re-triggered assignee, got %d", n)
		}
	})
}

func TestCLICommentUpdateSuppression(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "multica")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", binary, "../multica").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	t.Setenv("MULTICA_SERVER_URL", testServer.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", testWorkspaceID)
	t.Setenv("MULTICA_TOKEN", testToken)
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")

	type comment struct {
		ID       string `json:"id"`
		Content  string `json:"content"`
		ParentID string `json:"parent_id"`
	}
	runComment := func(content string, args ...string) comment {
		t.Helper()
		path := filepath.Join(dir, "comment.md")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(append([]string{"issue", "comment"}, args...), "--content-file", path)
		cmd := exec.Command(binary, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("CLI %s: %v\n%s", args[2], err, stderr.String())
		}
		var result comment
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("decode CLI response: %v\n%s", err, out)
		}
		return result
	}

	agentID := getAgentID(t)
	for _, trigger := range []string{"mention", "assignee"} {
		t.Run(trigger, func(t *testing.T) {
			var issueID string
			if trigger == "assignee" {
				issueID = createIssueAssignedToAgent(t, "CLI edit assignee suppression", agentID)
			} else {
				issueID = createIssue(t, "CLI edit mention suppression")
			}
			parent := runComment("임시 원문", "add", issueID)
			reply := runComment("임시 답글", "add", issueID, "--parent", parent.ID)
			clearTasks(t, issueID)

			content := "정정한 본문\n`literal\\n` $()\n"
			if trigger == "mention" {
				content += fmt.Sprintf("[@Agent](mention://agent/%s)\n", agentID)
			}
			edited := runComment(content, "update", parent.ID, "--suppress-agent-id", agentID)
			if edited.ID != parent.ID || edited.Content != content || edited.ParentID != "" {
				t.Fatalf("unexpected edited root: %+v", edited)
			}
			var storedParent, storedReply string
			if err := testPool.QueryRow(context.Background(),
				"SELECT parent_id::text, content FROM comment WHERE id = $1", reply.ID,
			).Scan(&storedParent, &storedReply); err != nil {
				t.Fatal(err)
			}
			if storedParent != parent.ID || storedReply != reply.Content {
				t.Fatalf("existing reply changed: parent=%s content=%q", storedParent, storedReply)
			}

			editedReply := runComment(content, "update", reply.ID, "--suppress-agent-id", agentID)
			if editedReply.ID != reply.ID || editedReply.ParentID != parent.ID || editedReply.Content != content {
				t.Fatalf("unexpected edited reply: %+v", editedReply)
			}
			var count int
			if err := testPool.QueryRow(context.Background(),
				"SELECT count(*) FROM agent_task_queue WHERE issue_id = $1", issueID,
			).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("suppressed edits created %d tasks, want 0", count)
			}

			runComment(content+"control", "update", parent.ID)
			if count := countPendingTasks(t, issueID); count != 1 {
				t.Fatalf("unsuppressed edit queued %d tasks, want 1", count)
			}
		})
	}
}
