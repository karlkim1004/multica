package handler

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgentRefreshPayloadIsOpaque(t *testing.T) {
	token := "PRIVATE_WS_SENTINEL_TOKEN"
	privateName := "PRIVATE_WS_SENTINEL_NAME"
	payload := agentRefreshPayload(map[string]any{
		"agent": AgentResponse{
			ID: "agent-id", Status: "idle", Name: privateName,
			Description: "PRIVATE_WS_SENTINEL_DESCRIPTION",
			Instructions: "private instructions", RuntimeConfig: map[string]any{
				"gateway": map[string]any{"token": token},
			},
		},
	})
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, sentinel := range []string{token, privateName, "PRIVATE_WS_SENTINEL_DESCRIPTION", "private instructions", "runtime_config"} {
		if strings.Contains(string(raw), sentinel) {
			t.Fatalf("opaque agent event exposed %q: %s", sentinel, raw)
		}
	}
	if payload["agent_id"] != "agent-id" || payload["status"] != "idle" {
		t.Fatalf("expected ID/status refresh signal, got %s", raw)
	}
}

func TestAgentRefreshPayloadKeepsExistingRefreshFields(t *testing.T) {
	payload := agentRefreshPayload(map[string]any{"agent_id": "agent-id", "status": "running", "skills": []string{"private-skill-name"}})
	if payload["agent_id"] != "agent-id" || payload["status"] != "running" {
		t.Fatalf("expected ID/status refresh signal, got %#v", payload)
	}
	if len(payload) != 2 {
		t.Fatalf("expected only ID and status, got %#v", payload)
	}
}
