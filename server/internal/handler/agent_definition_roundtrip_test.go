package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAgentDefinitionCreateGetRoundTrip(t *testing.T) {
	const name = "NEX-3114 fixture"
	const instructions = "합성 지침: 결과를 기록한다."
	const model = "gpt-5"
	const mcp = `{"mcpServers":{}}`
	runtimeID := createHandlerTestRuntimeWithProvider(t, "codex")
	skillID := insertHandlerTestSkill(t, "definition-roundtrip", "fixture")

	w := httptest.NewRecorder()
	req := newRequest("POST", "/api/agents", map[string]any{
		"name": name, "instructions": instructions, "model": model,
		"runtime_id": runtimeID, "mcp_config": json.RawMessage(mcp),
	})
	testHandler.CreateAgent(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201: %s", w.Code, w.Body.String())
	}
	var created AgentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := testPool.Exec(context.Background(), "DELETE FROM agent WHERE id = $1", created.ID); err != nil {
			t.Errorf("cleanup agent: %v", err)
		}
	})
	check := func(got AgentResponse) {
		t.Helper()
		if got.ID != created.ID || got.RuntimeID != runtimeID || got.Name != name ||
			got.Instructions != instructions || got.Model != model || got.McpConfigRedacted {
			t.Fatal("agent definition fields changed or unexpectedly redacted")
		}
		assertJSONEqual(t, got.McpConfig, mcp)
	}
	check(created)
	if len(created.Skills) != 0 {
		t.Fatal("create should not implicitly bind workspace skills")
	}

	w = httptest.NewRecorder()
	req = newRequest("POST", "/api/agents/"+created.ID+"/skills/add", map[string]any{
		"skill_ids": []string{skillID},
	})
	testHandler.AddAgentSkills(w, withURLParam(req, "id", created.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("bind status = %d, want 200: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = newRequest("GET", "/api/agents/"+created.ID, nil)
	testHandler.GetAgent(w, withURLParam(req, "id", created.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var got AgentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	check(got)
	if len(got.Skills) != 1 || got.Skills[0].ID != skillID {
		t.Fatal("workspace skill binding was not preserved")
	}
}
