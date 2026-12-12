package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNewCodexCatalog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name, output string
		fail         bool
	}{
		{"new", `{"models":[{"slug":"gpt-future-fixture","supported_reasoning_levels":[{"effort":"ultra"}]},{"slug":"gpt-5.5","supported_reasoning_levels":[{"effort":"high"}]},{"slug":"gpt-no-effort"},{"slug":"claude-other"}]}`, false},
		{"empty", `{"models":[]}`, true},
		{"malformed", "not-json", true},
		{"failed", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "codex")
			script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'codex 1.0'; exit 0; fi\n"
			if tc.name == "failed" {
				script += "exit 1\n"
			} else {
				script += "printf '%s' '" + tc.output + "'\n"
			}
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			models, err := ListModels(ctx, "codex", path)
			if tc.fail {
				if err == nil {
					t.Fatal("expected discovery error")
				}
				return
			}
			if err != nil || len(models) != 3 {
				t.Fatalf("models=%+v error=%v", models, err)
			}
			for _, pair := range []struct {
				model, level string
				want         bool
			}{
				{"gpt-future-fixture", "ultra", true}, {"gpt-future-fixture", "high", false}, {"gpt-5.5", "high", true}, {"gpt-no-effort", "high", false}, {"claude-other", "ultra", false},
			} {
				ok, err := ValidateThinkingLevel(ctx, "codex", path, pair.model, pair.level)
				if err != nil || ok != pair.want {
					t.Fatalf("%+v got %v %v", pair, ok, err)
				}
			}
			params := map[string]any{"model": "gpt-future-fixture"}
			applyCodexReasoningEffort(params, "ultra")
			raw, _ := json.Marshal(params)
			t.Logf("fixture thread/start raw: %s", raw)
			if string(raw) != `{"config":{"model_reasoning_effort":"ultra"},"model":"gpt-future-fixture"}` {
				t.Fatal(string(raw))
			}
		})
	}
}

func TestConfiguredClaudeCatalog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	ctx := context.Background()
	binary := writeFakeClaudeHelpBinary(t)
	t.Setenv("MULTICA_CLAUDE_MODEL_EFFORTS", `{"claude-future-fixture":["high"]}`)
	for _, level := range []string{"high", "xhigh"} {
		ok, err := ValidateThinkingLevel(ctx, "claude", binary, "claude-future-fixture", level)
		if err != nil || ok != (level == "high") {
			t.Fatalf("%s: %v %v", level, ok, err)
		}
	}
	args := buildClaudeArgs(ExecOptions{Model: "claude-future-fixture", ThinkingLevel: "high"}, nil)
	t.Logf("fixture Claude argv: %q", args)
	found := false
	for i := 0; i+3 < len(args); i++ {
		if args[i] == "--model" && args[i+1] == "claude-future-fixture" && args[i+2] == "--effort" && args[i+3] == "high" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing model/effort argv")
	}
	t.Setenv("MULTICA_CLAUDE_MODEL_EFFORTS", `{"gpt-other":["high"]}`)
	if _, err := ListModels(ctx, "claude", binary); err == nil {
		t.Fatal("wrong provider accepted")
	}
}
