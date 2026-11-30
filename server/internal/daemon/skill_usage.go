package daemon

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/skillbundle"
)

// skillUsageRecorder tracks explicit calls matched to an unambiguous assigned
// workspace skill name. It is used serially by the task's message drain.
type skillUsageRecorder struct {
	path        string
	workspaceID string
	skillIDs    map[string]string
	seen        map[string]struct{}
}

func newSkillUsageRecorder(root, workspaceID, provider string, skills []SkillData) *skillUsageRecorder {
	// The Claude adapter exposes native Skill tool calls. Other adapters
	// must have their event semantics verified before enabling attribution.
	if root == "" || workspaceID == "" || provider != "claude" || len(skills) == 0 {
		return nil
	}

	ids := make(map[string]string, len(skills))
	for _, skill := range skills {
		if _, duplicate := ids[skill.Name]; duplicate {
			ids[skill.Name] = ""
			continue
		}
		id, err := uuid.Parse(skill.ID)
		if err != nil || id == uuid.Nil || (skill.Source != "" && skill.Source != skillbundle.SourceWorkspace) {
			// Non-workspace skills still participate in ambiguity detection.
			ids[skill.Name] = ""
			continue
		}
		ids[skill.Name] = id.String()
	}
	return &skillUsageRecorder{
		path: filepath.Join(root, ".skill-usage.jsonl"), workspaceID: workspaceID,
		skillIDs: ids, seen: make(map[string]struct{}),
	}
}

type skillUsageEvent struct {
	WorkspaceID string    `json:"workspace_id"`
	SkillID     string    `json:"skill_id"`
	InvokedAt   time.Time `json:"invoked_at"`
}

func (r *skillUsageRecorder) observe(msg agent.Message, now time.Time, logger *slog.Logger) {
	if r == nil || msg.Tool != "Skill" || msg.CallID == "" {
		return
	}
	if _, duplicate := r.seen[msg.CallID]; duplicate {
		return
	}
	name, ok := msg.Input["skill"].(string)
	if !ok || name == "" {
		return
	}
	id := r.skillIDs[name]
	if id == "" {
		return
	}
	event := skillUsageEvent{WorkspaceID: r.workspaceID, SkillID: id, InvokedAt: now.UTC()}
	if err := appendSkillUsage(r.path, event); err != nil {
		logger.Warn("could not record skill invocation", "skill_id", id, "error", err)
		return
	}
	r.seen[msg.CallID] = struct{}{}
}

// Keep the journal at the workspace root, outside the per-task GC tree.
// This journal is append-only so an operator can aggregate any 30-day window.
func appendSkillUsage(path string, event skillUsageEvent) error {
	row, err := json.Marshal(event)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(append(row, '\n'))
	return errors.Join(writeErr, f.Close())
}
