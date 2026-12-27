package handler

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

const transcribeBodyLimit = 5 << 20

var sttClient = &http.Client{Timeout: 60 * time.Second}

// TranscribeAudio forwards a chat dictation recording to the local
// speech-to-text service (STT_URL). The recording is only held in memory.
func (h *Handler) TranscribeAudio(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireUserID(w, r); !ok {
		return
	}
	base := strings.TrimRight(os.Getenv("STT_URL"), "/")
	if base == "" {
		writeError(w, http.StatusServiceUnavailable, "speech recognition is not configured")
		return
	}

	audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, transcribeBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "audio is too large")
			return
		}
		writeError(w, http.StatusBadRequest, "could not read audio")
		return
	}
	if len(audio) == 0 {
		writeError(w, http.StatusBadRequest, "audio is empty")
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, base+"/transcribe", bytes.NewReader(audio))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "speech recognition is unavailable")
		return
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := sttClient.Do(req)
	if err != nil {
		slog.Warn("transcribe: speech service request failed", "error", err)
		writeError(w, http.StatusBadGateway, "speech recognition is unavailable")
		return
	}
	defer res.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}
