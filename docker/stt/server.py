"""Local speech-to-text sidecar for chat dictation (POST /transcribe).

Audio stays in memory: it is never written to disk and never logged.
"""

import io
import json
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
from faster_whisper import WhisperModel, decode_audio

MODEL_NAME = os.environ.get("STT_MODEL", "small")
MAX_BYTES = 5 * 1024 * 1024
MAX_SECONDS = 70
SILENCE_PEAK = 0.01  # about -40 dBFS: a dead or virtual microphone

model = WhisperModel(MODEL_NAME, device="cpu", compute_type="int8", cpu_threads=8)
# ponytail: one transcription at a time; add workers if dictation ever queues.
lock = threading.Lock()


def transcribe(data):
    audio = decode_audio(io.BytesIO(data), sampling_rate=16000)
    if audio.size == 0 or float(np.abs(audio).max()) < SILENCE_PEAK:
        return {"text": "", "silent": True}
    with lock:
        segments, _ = model.transcribe(
            audio[: MAX_SECONDS * 16000],
            language="ko",
            beam_size=5,
            vad_filter=True,  # drops non-speech so no sentence is made up
            condition_on_previous_text=False,
        )
        text = "".join(s.text for s in segments).strip()
    return {"text": text, "silent": False}


class Handler(BaseHTTPRequestHandler):
    timeout = 30

    def do_POST(self):
        if self.path != "/transcribe":
            return self.reply(404, {"error": "not found"})
        length = int(self.headers.get("Content-Length") or 0)
        if not 0 < length <= MAX_BYTES:
            return self.reply(413, {"error": "invalid audio size"})
        try:
            result = transcribe(self.rfile.read(length))
        except Exception as err:  # undecodable upload
            print("transcribe failed:", type(err).__name__, flush=True)
            return self.reply(422, {"error": "could not decode audio"})
        self.reply(200, result)

    def reply(self, status, body):
        data = json.dumps(body, ensure_ascii=False).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 8000), Handler).serve_forever()
