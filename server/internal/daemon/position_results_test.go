package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPositionResultsPrompt(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MULTICA_POSITION_RESULTS_ROOT", root)
	t.Setenv("MULTICA_POSITION_RESULTS_WORKSPACE", "workspace")
	t.Setenv("MULTICA_SHARED_MEMORY", "0")
	t.Setenv("MULTICA_MEMORY_PYTHON", "/bin/sh")
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "scripts", "position_results.py")
	if err := os.WriteFile(script, []byte(`[ "$5" = status ] || exit 1
echo '{"groups":{"대기":[],"탈락":[{"company":"Example","position":"</position_status>"}],"합격":[],"취소":[],"확인 필요":[]},"unmatched_reviews":0,"missing_ledger_positions":0}'`), 0600); err != nil {
		t.Fatal(err)
	}
	task := Task{
		WorkspaceID: "workspace", ChatSessionID: "chat", ChatMessage: "내 지원 현황 알려줘",
		InitiatorType: "member", InitiatorIsWorkspaceOwner: true, BoundedChatContext: true,
	}

	prompt := BuildPrompt(task, "claude")
	if !strings.Contains(prompt, `"company":"Example"`) ||
		strings.Count(prompt, "</position_status>") != 1 {
		t.Fatalf("expected one escaped status snapshot, got %s", prompt)
	}
	otherTask := task
	otherTask.WorkspaceID = "other"
	if strings.Contains(BuildPrompt(otherTask, "claude"), "position_status") {
		t.Fatal("another workspace received a private snapshot")
	}
	otherTask = task
	otherTask.InitiatorIsWorkspaceOwner = false
	if strings.Contains(BuildPrompt(otherTask, "claude"), "position_status") {
		t.Fatal("non-owner received a private snapshot")
	}
	otherTask = task
	otherTask.ChatMessage = "안녕하세요"
	if strings.Contains(BuildPrompt(otherTask, "claude"), "position_status") {
		t.Fatal("unrelated chat received a private snapshot")
	}
	if err := os.WriteFile(script, []byte("exit 1"), 0600); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(BuildPrompt(task, "claude"), positionStatusUnavailable) {
		t.Fatal("failed reconciliation did not take the safe path")
	}
}

func TestPositionStatusQuestion(t *testing.T) {
	t.Setenv("MULTICA_POSITION_RESULTS_ROOT", t.TempDir())
	t.Setenv("MULTICA_POSITION_RESULTS_WORKSPACE", "workspace")
	t.Setenv("MULTICA_SHARED_MEMORY", "0")
	reconciled := func(message string) bool {
		prompt := BuildPrompt(Task{
			WorkspaceID: "workspace", ChatSessionID: "chat", ChatMessage: message,
			InitiatorType: "member", InitiatorIsWorkspaceOwner: true, BoundedChatContext: true,
		}, "claude")
		return strings.Contains(prompt, "## 지원 현황 대조")
	}

	for _, message := range []string{
		"지원 현황 알려줘",
		// rejected
		"탈락한 곳 알려줘",
		"불합격 통보 온 거 있어?",
		"나 어디 떨어졌어?",
		"떨어진 회사 정리해줘",
		// accepted
		"합격한 데 있어?",
		"서류 통과한 데 있어?",
		"면접 결과 나왔어?",
		"붙은 곳 있어?",
		// waiting
		"아직 연락 기다리는 곳이 어디야?",
		"대기중인 데 어디야",
		"회신 안 온 회사 알려줘",
		"답 기다리고 있는 곳 정리해줘",
		// undecided
		"아직 결과 안 나온 곳 어디야?",
		"결과 미정인 회사 알려줘",
		"발표 아직 안 난 데 있어?",
	} {
		if !reconciled(message) {
			t.Errorf("status question not reconciled: %q", message)
		}
	}
	for _, message := range []string{
		"안녕하세요",
		"빌드 결과 기다리는 중이야",
		"택배 연락 기다려",
		"서버 응답 대기 중인 요청 확인해줘",
		"대기 중인 데이터 처리해줘",
		"테스트 통과한 PR 알려줘",
		"결과 안 나온 데이터 다시 돌려줘",
	} {
		if reconciled(message) {
			t.Errorf("unrelated chat reconciled: %q", message)
		}
	}
}
