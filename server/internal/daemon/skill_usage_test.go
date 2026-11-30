package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

func TestExecuteAndDrainRecordsSkillUsage(t *testing.T) {
	root := t.TempDir()
	const skillID = "11111111-1111-4111-8111-111111111111"
	const workspaceID = "22222222-2222-4222-8222-222222222222"
	skills := []SkillData{
		{ID: skillID, Name: "review", Source: "workspace"},
		{ID: skillID, Name: "ambiguous", Source: "workspace"},
		{ID: "builtin:ambiguous", Name: "ambiguous", Source: "builtin"},
	}
	call := func(id, name string) agent.Message {
		return agent.Message{Type: agent.MessageToolUse, Tool: "Skill", CallID: id,
			Input: map[string]any{"skill": name, "args": "must not be persisted"}}
	}
	d := newTestDaemon(t)
	start := time.Now()
	recorder := newSkillUsageRecorder(root, workspaceID, "claude", skills)
	for _, run := range []struct {
		recorder *skillUsageRecorder
		messages []agent.Message
	}{
		{recorder, []agent.Message{call("1", "review"), call("1", "review"), call("2", "unknown"), call("3", "ambiguous"), call("", "review")}},
		{recorder, []agent.Message{call("1", "review")}},
		{newSkillUsageRecorder(root, workspaceID, "codex", skills), []agent.Message{call("4", "review")}},
		{newSkillUsageRecorder(root, workspaceID, "claude", skills), []agent.Message{call("5", "review")}},
	} {
		backend := &fakeBackend{messages: run.messages, results: []agent.Result{{Status: "completed"}}}
		if _, _, err := d.executeAndDrain(context.Background(), backend, "prompt", agent.ExecOptions{}, slog.Default(), "task", run.recorder); err != nil {
			t.Fatal(err)
		}
	}

	f, err := os.Open(filepath.Join(root, ".skill-usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	count := 0
	for scanner.Scan() {
		var event skillUsageEvent
		decoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event.SkillID != skillID || event.WorkspaceID != workspaceID ||
			event.InvokedAt.Before(start) || event.InvokedAt.After(time.Now()) || event.InvokedAt.Location() != time.UTC {
			t.Fatalf("unexpected skill usage event: %+v", event)
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("got %d events, want 2", count)
	}
}
