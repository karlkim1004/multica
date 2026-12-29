package handler

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestTaskContentMappersAreGuarded fails when a handler maps a task or an
// autopilot run without checking the reader. Use tasksToResponse,
// taskToCallerResponse or runToCallerResponse instead.
func TestTaskContentMappersAreGuarded(t *testing.T) {
	allowed := map[string]int{
		"agent.go taskToResponse":        1, // definition
		"task_privacy.go taskToResponse": 2, // the guarded wrappers
		"daemon.go taskToResponse":       1, // claim: the daemon needs the full task to run it
		"autopilot.go runToResponse":     2, // definition and guarded wrapper
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	raw := regexp.MustCompile(`\b(taskToResponse|runToResponse)\(`)
	got := map[string]int{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range raw.FindAllSubmatch(src, -1) {
			got[file+" "+string(m[1])]++
		}
	}
	for use, n := range got {
		if n > allowed[use] {
			t.Errorf("%s used %d times, want at most %d", use, n, allowed[use])
		}
	}
	if len(got) != len(allowed) {
		t.Errorf("mapper uses = %v, want %v", got, allowed)
	}
}
