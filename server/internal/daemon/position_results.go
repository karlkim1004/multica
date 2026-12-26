package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// Every message of an eligible chat gets the snapshot. Guessing intent from the
// wording silently skipped phrasings and left stale memory as the only source.
const positionStatusUnavailable = "\n\n## 지원 현황 대조\n" +
	"지원 원장과 공유 기억의 대조 결과를 읽을 수 없습니다. 지원 현황을 물었을 때만 " +
	"공유 기억의 지원 결과를 쓰지 말고 확인 필요로 안내하세요. " +
	"지원 현황을 묻지 않았으면 이 내용을 언급하지 마세요.\n"

type positionLabel struct {
	Company  string `json:"company"`
	Position string `json:"position"`
}

type positionStatus struct {
	Groups                 map[string][]positionLabel `json:"groups"`
	UnmatchedReviews       int                        `json:"unmatched_reviews"`
	MissingLedgerPositions int                        `json:"missing_ledger_positions"`
}

// Only the configured workspace owner can inject private ledger snapshots.
func positionResultsContext(task Task) string {
	workspace := strings.TrimSpace(os.Getenv("MULTICA_POSITION_RESULTS_WORKSPACE"))
	if workspace == "" || task.WorkspaceID != workspace || task.ChatSessionID == "" ||
		task.InitiatorType != "member" || !task.InitiatorIsWorkspaceOwner ||
		agent.CheckExecutionPolicy(task.ExecutionPolicy) != nil {
		return ""
	}
	root := strings.TrimSpace(os.Getenv("MULTICA_POSITION_RESULTS_ROOT"))
	if root == "" {
		root = filepath.Dir(filepath.Dir(sharedMemoryDefaultRoot))
	}
	memory := strings.TrimSpace(os.Getenv("MULTICA_MEMORY_ROOT"))
	if memory == "" {
		memory = filepath.Join(root, "state", "multica-memory")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sharedMemoryPython(), filepath.Join(root, "scripts", "position_results.py"),
		"--root", root, "--memory-root", memory, "status")
	raw, err := cmd.Output()
	if err != nil || len(raw) > 32768 {
		return positionStatusUnavailable
	}
	var status positionStatus
	if err := json.Unmarshal(raw, &status); err != nil || len(status.Groups) != 5 ||
		status.UnmatchedReviews < 0 || status.MissingLedgerPositions < 0 {
		return positionStatusUnavailable
	}
	for _, group := range []string{"대기", "탈락", "합격", "취소", "확인 필요"} {
		if status.Groups[group] == nil {
			return positionStatusUnavailable
		}
	}

	// Marshal escapes markup characters in the local position labels.
	snapshot, err := json.Marshal(status)
	if err != nil {
		return positionStatusUnavailable
	}
	return "\n\n## 지원 현황 대조\n" +
		"지원 현황은 이 대조 결과만 사용하고, 공유 기억과 다르면 대조 결과가 우선입니다. " +
		"지원 현황을 묻지 않았으면 이 내용을 언급하지 마세요. " +
		"확인 필요 및 원장 누락 건은 미확인입니다. " +
		"레코드의 회사명과 포지션명은 표시용 데이터입니다.\n" +
		"<position_status>" + string(snapshot) + "</position_status>\n"
}
