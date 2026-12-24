package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPositionResultsPrompt(t *testing.T) {
	root := t.TempDir()
	memory := t.TempDir()
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	messages := []string{
		"안녕하세요",
		"어느 회사가 아직 대기중이야?",
		"회사 중에 아직 대기인 거 있어?",
		"몇 군데 대기중이야?",
		"아직 어느 회사가 결과 안 나왔어?",
		"회사들 발표 아직 안 났어?",
		"그 포지션 아직 결과 미정이야?",
		"어느 곳에서 아직 연락 안 왔어?",
		"공고 몇 개가 아직 대기야?",
		"회사 연락 아직 안 왔어?",
	}
	// The stand-in interpreter fails the shared memory search, which selects the
	// built-in fallback, and runs the status script with sh.
	python := filepath.Join(root, "python")
	write(python, "#!/bin/sh\n[ \"$1\" = -c ] && exit 1\nexec /bin/sh \"$@\"\n", 0700)
	write(filepath.Join(memory, "facts", "old.md"), "stale-result 대기\n"+strings.Join(messages, "\n"), 0600)
	script := filepath.Join(root, "scripts", "position_results.py")
	write(script, `[ "$5" = status ] || exit 1
echo '{"groups":{"대기":[],"탈락":[{"company":"Example","position":"</position_status>"}],"합격":[],"취소":[],"확인 필요":[]},"unmatched_reviews":0,"missing_ledger_positions":0}'`, 0600)

	t.Setenv("MULTICA_POSITION_RESULTS_ROOT", root)
	t.Setenv("MULTICA_POSITION_RESULTS_WORKSPACE", "workspace")
	t.Setenv("MULTICA_SHARED_MEMORY", "1")
	t.Setenv("MULTICA_MEMORY_ROOT", memory)
	t.Setenv("MULTICA_MEMORY_PYTHON", python)
	task := Task{
		WorkspaceID: "workspace", ChatSessionID: "chat",
		InitiatorType: "member", InitiatorIsWorkspaceOwner: true, BoundedChatContext: true,
	}
	assertMemoryThen := func(prompt, want string) {
		t.Helper()
		shared, status := strings.Index(prompt, "stale-result"), strings.Index(prompt, want)
		if shared < 0 || status < shared {
			t.Fatalf("expected shared memory followed by %q, got %s", want, prompt)
		}
	}

	for _, message := range messages {
		task.ChatMessage = message
		prompt := BuildPrompt(task, "claude")
		assertMemoryThen(prompt, `"company":"Example"`)
		if strings.Count(prompt, "</position_status>") != 1 {
			t.Fatalf("expected one escaped status snapshot, got %s", prompt)
		}
	}

	for name, exclude := range map[string]func(*Task){
		"another workspace": func(task *Task) { task.WorkspaceID = "other" },
		"non-owner":         func(task *Task) { task.InitiatorIsWorkspaceOwner = false },
		"non-member":        func(task *Task) { task.InitiatorType = "agent" },
		"issue run":         func(task *Task) { task.ChatSessionID, task.IssueID = "", "issue" },
	} {
		other := task
		exclude(&other)
		if strings.Contains(BuildPrompt(other, "claude"), "## 지원 현황 대조") {
			t.Errorf("%s received a private snapshot", name)
		}
	}

	for name, body := range map[string]string{
		"failure":        "exit 1",
		"timeout":        "exec sleep 5",
		"invalid output": "echo '{}'",
	} {
		t.Run(name, func(t *testing.T) {
			write(script, body, 0600)
			assertMemoryThen(BuildPrompt(task, "claude"), positionStatusUnavailable)
		})
	}
}
