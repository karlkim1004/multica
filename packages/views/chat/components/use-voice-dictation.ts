import { useCallback, useEffect, useRef, useState } from "react";
import { api } from "@multica/core/api";
import { createLogger } from "@multica/core/logger";

const logger = createLogger("chat.voice");
const MAX_RECORDING_MS = 60_000;
/** Stop this long after the last sound once the user has spoken. */
const PAUSE_MS = 3_500;
/** Stop if nothing at all is heard for this long (dead microphone). */
const NO_SIGNAL_MS = 8_000;
const SOUND_RMS = 0.015;
const LEVEL_POLL_MS = 200;

export type VoiceState = "idle" | "recording" | "transcribing";
export type VoiceNotice =
  | "listening"
  | "transcribing"
  | "complete"
  | "mic_silent"
  | "no_speech"
  | "permission_denied"
  | "audio_unavailable"
  | "service_unavailable"
  | "active_screen_only"
  | "failed";

function canRecord(): boolean {
  return (
    typeof window !== "undefined" &&
    typeof window.MediaRecorder === "function" &&
    typeof navigator.mediaDevices?.getUserMedia === "function"
  );
}

/** Ends the recording on a pause. Skipped when the level cannot be measured. */
function watchLevel(context: AudioContext, stream: MediaStream, stop: () => void) {
  const analyser = context.createAnalyser();
  context.createMediaStreamSource(stream).connect(analyser);
  const samples = new Float32Array(analyser.fftSize);
  const startedAt = Date.now();
  let lastSoundAt = 0;
  return setInterval(() => {
    if (context.state !== "running") return;
    analyser.getFloatTimeDomainData(samples);
    const rms = Math.sqrt(samples.reduce((sum, v) => sum + v * v, 0) / samples.length);
    const now = Date.now();
    if (rms > SOUND_RMS) lastSoundAt = now;
    else if (lastSoundAt ? now - lastSoundAt > PAUSE_MS : now - startedAt > NO_SIGNAL_MS) stop();
  }, LEVEL_POLL_MS);
}

/**
 * Records the microphone and has our own server turn it into text, so
 * dictation does not depend on the browser's speech recognition service.
 * The recording is discarded when `scopeKey` changes or the input unmounts.
 */
export function useVoiceDictation(scopeKey: string, onText: (text: string) => void) {
  const [supported, setSupported] = useState<boolean | null>(null);
  const [state, setState] = useState<VoiceState>("idle");
  const [notice, setNotice] = useState<VoiceNotice | null>(null);
  // One object per recording; `cancelled` makes late async results no-ops.
  const sessionRef = useRef<{ cancelled: boolean; stop: () => void } | null>(null);
  const onTextRef = useRef(onText);
  onTextRef.current = onText;

  useEffect(() => setSupported(canRecord()), []);

  useEffect(() => {
    const stopWhenHidden = () => {
      if (document.visibilityState !== "visible") sessionRef.current?.stop();
    };
    document.addEventListener("visibilitychange", stopWhenHidden);
    return () => {
      document.removeEventListener("visibilitychange", stopWhenHidden);
      const session = sessionRef.current;
      sessionRef.current = null;
      if (!session) return;
      session.cancelled = true;
      session.stop();
      setState("idle");
      setNotice(null);
    };
  }, [scopeKey]);

  const start = useCallback(async () => {
    if (document.visibilityState !== "visible") {
      setNotice("active_screen_only");
      return;
    }
    const session = { cancelled: false, stop: () => {} };
    sessionRef.current = session;
    let stopRequested = false;
    session.stop = () => {
      stopRequested = true;
    };
    setState("recording");
    setNotice("listening");

    // Created inside the click so Safari lets it run.
    const context = typeof AudioContext === "function" ? new AudioContext() : null;
    void context?.resume?.();
    let stream: MediaStream | null = null;
    let levelTimer: ReturnType<typeof setInterval> | undefined;
    let limitTimer: ReturnType<typeof setTimeout> | undefined;
    const release = () => {
      clearInterval(levelTimer);
      clearTimeout(limitTimer);
      stream?.getTracks().forEach((track) => track.stop());
      void context?.close?.();
    };
    const finish = (next: VoiceNotice) => {
      if (session.cancelled) return;
      sessionRef.current = null;
      setState("idle");
      setNotice(next);
    };

    try {
      stream = await navigator.mediaDevices.getUserMedia({ audio: true });
      if (session.cancelled || stopRequested) {
        release();
        finish("complete");
        return;
      }
      const recorder = new MediaRecorder(stream, { audioBitsPerSecond: 32_000 });
      const chunks: Blob[] = [];
      recorder.ondataavailable = (event) => {
        if (event.data.size > 0) chunks.push(event.data);
      };
      recorder.onstop = async () => {
        release();
        if (session.cancelled) return;
        setState("transcribing");
        setNotice("transcribing");
        try {
          const result = await api.transcribeAudio(
            new Blob(chunks, { type: recorder.mimeType }),
          );
          if (session.cancelled) return;
          if (result.silent) return finish("mic_silent");
          if (!result.text) return finish("no_speech");
          onTextRef.current(result.text);
          finish("complete");
        } catch (err) {
          logger.warn("transcription failed", err);
          finish("service_unavailable");
        }
      };
      session.stop = () => {
        if (recorder.state !== "inactive") recorder.stop();
      };
      recorder.start();
      limitTimer = setTimeout(session.stop, MAX_RECORDING_MS);
      if (context) levelTimer = watchLevel(context, stream, session.stop);
    } catch (err) {
      release();
      const name = err instanceof Error ? err.name : "";
      finish(
        name === "NotAllowedError" || name === "SecurityError"
          ? "permission_denied"
          : name === "NotFoundError" || name === "NotReadableError"
            ? "audio_unavailable"
            : "failed",
      );
    }
  }, []);

  const toggle = useCallback(() => {
    if (sessionRef.current) sessionRef.current.stop();
    else void start();
  }, [start]);

  return { supported, state, notice, toggle };
}
