package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Capture at the child process boundary, not from parent-side argument builders.
func TestDiscoveredCodexModelProcessReceipt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	dir := t.TempDir()
	binary := writeFakeCodexAppServer(t, `
if [ "$1" = debug ]; then
  printf '%s\n' '{"models":[{"slug":"gpt-future-fixture","supported_reasoning_levels":[{"effort":"ultra"}]}]}'
  exit 0
fi
[ "$1" = app-server ] || exit 2
IFS= read -r line || exit 3
echo '{"jsonrpc":"2.0","id":1,"result":{}}'
IFS= read -r line || exit 4
IFS= read -r line || exit 5
printf '%s\n' "$line" > thread-start.json
echo '{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"thr-fixture"}}}'
IFS= read -r line || exit 6
echo '{"jsonrpc":"2.0","id":3,"result":{}}'
echo '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"thr-fixture","turn":{"id":"turn-fixture","status":"completed"}}}'
`)
	opts := ExecOptions{Model: "gpt-future-fixture", ThinkingLevel: "ultra", Cwd: dir, Timeout: 5 * time.Second}
	assertFixtureEffort(t, "codex", binary, opts)
	result := executeFakeCodex(t, binary, opts)
	if result.Status != "completed" {
		t.Fatalf("fixture execution: %+v", result)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "thread-start.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("child received JSON-RPC: %s", raw)
	var received struct {
		Method string `json:"method"`
		Params struct {
			Model  string            `json:"model"`
			Config map[string]string `json:"config"`
		} `json:"params"`
	}
	if err := json.Unmarshal(raw, &received); err != nil {
		t.Fatal(err)
	}
	if received.Method != "thread/start" || received.Params.Model != opts.Model || received.Params.Config["model_reasoning_effort"] != opts.ThinkingLevel {
		t.Fatalf("unexpected process receipt: %s", raw)
	}
}

func TestConfiguredClaudeModelProcessReceipt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "claude")
	writeTestExecutable(t, binary, []byte(`#!/bin/sh
if [ "$1" = --version ]; then echo 'claude 0.0.0-test'; exit 0; fi
if [ "$1" = --help ]; then
  echo '  --effort <level>    Effort level for the current session (low, medium, high, xhigh, max)'
  exit 0
fi
printf '%s\n' "$@" > argv.txt
IFS= read -r line || exit 3
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-fixture","result":"done"}'
`))
	t.Setenv("MULTICA_CLAUDE_MODEL_EFFORTS", `{"claude-future-fixture":["high"]}`)
	opts := ExecOptions{Model: "claude-future-fixture", ThinkingLevel: "high", Cwd: dir, Timeout: 5 * time.Second}
	assertFixtureEffort(t, "claude", binary, opts)
	backend, err := New("claude", Config{ExecutablePath: binary, Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	session, err := backend.Execute(context.Background(), "fixture prompt", opts)
	if err != nil {
		t.Fatal(err)
	}
	for range session.Messages {
	}
	result := <-session.Result
	if result.Status != "completed" {
		t.Fatalf("fixture execution: %+v", result)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "argv.txt"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	t.Logf("child received argv: %q", args)
	var modelEffort []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--model" || args[i] == "--effort" {
			if i+1 >= len(args) {
				t.Fatalf("missing value: %q", args)
			}
			modelEffort = append(modelEffort, args[i], args[i+1])
			i++
		}
	}
	if want := []string{"--model", opts.Model, "--effort", opts.ThinkingLevel}; !reflect.DeepEqual(modelEffort, want) {
		t.Fatalf("received %q, want %q", modelEffort, want)
	}
}

func assertFixtureEffort(t *testing.T, provider, binary string, opts ExecOptions) {
	t.Helper()
	ok, err := ValidateThinkingLevel(context.Background(), provider, binary, opts.Model, opts.ThinkingLevel)
	if err != nil || !ok {
		t.Fatalf("fixture capability: supported=%v err=%v", ok, err)
	}
}
