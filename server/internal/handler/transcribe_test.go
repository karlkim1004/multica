package handler

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func transcribeRequest(userID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/transcribe", bytes.NewBufferString(body))
	if userID != "" {
		req.Header.Set("X-User-ID", userID)
	}
	w := httptest.NewRecorder()
	(&Handler{}).TranscribeAudio(w, req)
	return w
}

func TestTranscribeAudio(t *testing.T) {
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/transcribe" || string(got) != "audio" {
			t.Errorf("unexpected upstream request %s %q", r.URL.Path, got)
		}
		_, _ = w.Write([]byte(`{"text":"안녕하세요","silent":false}`))
	}))
	defer stt.Close()
	t.Setenv("STT_URL", stt.URL)

	if w := transcribeRequest("", "audio"); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: got %d", w.Code)
	}
	if w := transcribeRequest("u1", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("empty: got %d", w.Code)
	}
	if w := transcribeRequest("u1", strings.Repeat("a", transcribeBodyLimit+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: got %d", w.Code)
	}
	if w := transcribeRequest("u1", "audio"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "안녕하세요") {
		t.Fatalf("ok: got %d %s", w.Code, w.Body)
	}

	t.Setenv("STT_URL", "")
	if w := transcribeRequest("u1", "audio"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured: got %d", w.Code)
	}
}
