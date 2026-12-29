import { createHash, timingSafeEqual } from "node:crypto";
import { NextResponse } from "next/server";
import { readFile } from "node:fs/promises";

export const dynamic = "force-dynamic";
export const runtime = "nodejs";

const DEFAULT_TOKEN_SNAPSHOT_PATH = "/home/iaas/nexai/state/token_snapshot.json";
const DEFAULT_CODEX_STATUS_SNAPSHOT_PATH = "/home/iaas/nexai/state/codex_status_snapshot.json";
const DEFAULT_GEMINI_QUOTA_SNAPSHOT_PATH = "/home/iaas/nexai/state/gemini_quota_snapshot.json";
const DEFAULT_GEMINI_APP_QUOTA_SNAPSHOT_PATH = "/home/iaas/nexai/state/gemini_app_quota_snapshot.json";
const MAX_AGE_MS = 30 * 60 * 1000;
// The app collector runs every 30 minutes; leave five minutes for scheduler/runtime jitter.
const GEMINI_APP_MAX_AGE_MS = 35 * 60 * 1000;
const DEFAULT_CLAUDE_RUNTIME_PATH = "/home/iaas/nexai/state/runtime_snapshot_claude.json";

type TokenSnapshot = Record<string, unknown>;
const KST_TIME_ZONE = "Asia/Seoul";
const WEEK_DAYS = ["금", "토", "일", "월", "화", "수", "목"] as const;

function numberFrom(snapshot: TokenSnapshot, keys: string[], fallback = 0) {
	for (const key of keys) {
		const value = snapshot[key];
		if (typeof value === "number" && Number.isFinite(value)) {
			return Math.max(0, Math.min(100, value));
		}
		if (typeof value === "string") {
			const parsed = Number.parseFloat(value);
			if (Number.isFinite(parsed)) {
				return Math.max(0, Math.min(100, parsed));
			}
		}
	}
	return fallback;
}

function optionalStringFrom(snapshot: TokenSnapshot, keys: string[]) {
	for (const key of keys) {
		const value = snapshot[key];
		if (typeof value === "string" && value.length > 0) {
			return value;
		}
	}
	return undefined;
}

function nullableNumberFrom(snapshot: TokenSnapshot, keys: string[]) {
	const value = numberFrom(snapshot, keys, Number.NaN);
	return Number.isFinite(value) ? value : null;
}

function usageFromFreshCodexStatus(snapshot: TokenSnapshot, usedKeys: string[], remainingKeys: string[]) {
	const used = nullableNumberFrom(snapshot, usedKeys);
	if (used !== null) return used;
	const remaining = nullableNumberFrom(snapshot, remainingKeys);
	return remaining === null ? null : Math.max(0, Math.min(100, 100 - remaining));
}

function observedAt(snapshot: TokenSnapshot) {
	const raw = snapshot.produced_at ?? snapshot.last_observed_at ?? snapshot.recorded_at ?? snapshot.updated_at ?? snapshot.timestamp;
	const ms = typeof raw === "number" ? raw * 1000 : typeof raw === "string" ? Date.parse(raw) : Number.NaN;
	return Number.isFinite(ms) ? new Date(ms).toISOString() : null;
}

function snapshotState(snapshot: TokenSnapshot, observed: string | null, maxAgeMs = MAX_AGE_MS) {
	if (snapshot.invalid === true || snapshot.healthy === false || !observed) return "unavailable";
	const age = Date.now() - Date.parse(observed);
	return age < -60_000 || age > maxAgeMs ? "stale" : "available";
}

function resetTimestamp(value: unknown): string | null {
	const ms = typeof value === "number" && value > 0 ? value * 1000
		: typeof value === "string" && /^\d{4}-\d{2}-\d{2}T.*(?:Z|[+-]\d{2}:\d{2})$/.test(value) ? Date.parse(value) : Number.NaN;
	return Number.isFinite(ms) && !Number.isNaN(new Date(ms).getTime()) ? new Date(ms).toISOString() : null;
}

function formatResetAt(value: string | undefined) {
	if (!value) return "—";
	const date = new Date(value);
	if (Number.isNaN(date.getTime())) return "—";
	const parts = new Intl.DateTimeFormat("ko-KR", {
		timeZone: KST_TIME_ZONE,
		weekday: "short",
		hour: "numeric",
		minute: "2-digit",
		hour12: true,
	}).formatToParts(date);
	const part = (type: Intl.DateTimeFormatPartTypes) => parts.find((p) => p.type === type)?.value ?? "";
	const period = part("dayPeriod");
	return `(${part("weekday")}) ${period} ${part("hour")}:${part("minute")}에 재설정`;
}

function weeklyResetStatus(sevenDayResetsAt: string | undefined) {
	if (!sevenDayResetsAt) {
		return { weeklyProgressPct: 0, resetLabel: "-", weekDayIndex: 0 };
	}
	const resetAt = new Date(sevenDayResetsAt);
	if (Number.isNaN(resetAt.getTime())) {
		return { weeklyProgressPct: 0, resetLabel: "-", weekDayIndex: 0 };
	}
	const hoursUntilReset = Math.max(0, (resetAt.getTime() - Date.now()) / 3_600_000);
	const hoursSinceReset = Math.max(0, 168 - hoursUntilReset);
	const daysUntilReset = hoursUntilReset / 24;
	const resetLabel =
		hoursUntilReset < 1
			? "곧 리셋"
			: hoursUntilReset < 24
				? `${Math.floor(hoursUntilReset)}시간 후 리셋`
				: daysUntilReset < 1.5
					? "내일 리셋"
					: `${Math.floor(daysUntilReset)}일 후 리셋`;
	return {
		weeklyProgressPct: Math.max(0, Math.min(100, Math.round((hoursSinceReset / 168) * 100))),
		resetLabel,
		weekDayIndex: Math.max(0, Math.min(WEEK_DAYS.length - 1, Math.floor(hoursSinceReset / 24))),
	};
}

async function readJsonSnapshot(pathname: string): Promise<TokenSnapshot> {
	try {
		const parsed: unknown = JSON.parse(await readFile(pathname, "utf8"));
		return parsed !== null && typeof parsed === "object" && !Array.isArray(parsed) ? parsed as TokenSnapshot : {};
	} catch { return {}; }
}

// A secondary server has no local snapshot producers; it can relay the primary's
// status instead, identifying itself with the shared relay token. A failed relay falls through to the local snapshots,
// which report "unavailable" when absent.
async function readUpstreamStatus(url: string): Promise<TokenSnapshot | null> {
	try {
		const token = process.env.NEXAI_LLM_LIMIT_RELAY_TOKEN;
		const response = await fetch(url, {
			cache: "no-store",
			redirect: "error",
			signal: AbortSignal.timeout(5000),
			...(token ? { headers: { [RELAY_HEADER]: token } } : {}),
		});
		if (!response.ok) return null;
		const parsed: unknown = await response.json();
		return parsed !== null && typeof parsed === "object" && !Array.isArray(parsed) ? parsed as TokenSnapshot : null;
	} catch { return null; }
}

const RELAY_HEADER = "x-nexai-limit-relay";

// Another screen server of ours that has already checked its own caller.
function isTrustedRelay(request: Request): boolean {
	const expected = process.env.NEXAI_LLM_LIMIT_RELAY_TOKEN ?? "";
	const given = request.headers.get(RELAY_HEADER) ?? "";
	if (expected.length < 32 || !given) return false;
	const digest = (value: string) => createHash("sha256").update(value).digest();
	return timingSafeEqual(digest(given), digest(expected));
}

function unauthorized() {
	return NextResponse.json({ error: "unauthorized" }, { status: 401, headers: { "Cache-Control": "no-store" } });
}

function forbidden() {
	return NextResponse.json({ error: "forbidden" }, { status: 403, headers: { "Cache-Control": "no-store" } });
}

function unavailable() {
	return NextResponse.json({ error: "authentication unavailable" }, { status: 503, headers: { "Cache-Control": "no-store" } });
}

// Null when the caller may read the status, otherwise the refusal to send.
async function refuse(request: Request): Promise<Response | null> {
	if (isTrustedRelay(request)) return null;
	const cookie = request.headers.get("cookie") ?? "";
	const authorization = request.headers.get("authorization") ?? "";
	if (/^Bearer\s+\S+$/i.test(authorization)) return refuseApp(authorization);
	if (cookie.split(";").some((item) => item.trim().startsWith("multica_auth="))) return refuseUser(cookie);
	return unauthorized();
}

// The AIDO app sends its own credential; the AIDO server that issued it answers 200 to the owner's only.
async function refuseApp(authorization: string): Promise<Response | null> {
	const base = process.env.AIDO_API_URL;
	if (!base) return unavailable();
	try {
		const response = await fetch(new URL(`/api/aido/service-access?service=${APP_SERVICE}`, base), {
			headers: { authorization },
			cache: "no-store",
			redirect: "error",
			signal: AbortSignal.timeout(5000),
		});
		if (response.status === 401) return unauthorized();
		if (response.status === 403) return forbidden();
		if (!response.ok) return unavailable();
		// A 200 from some other page at a wrong address is not an approval.
		const access = await response.json() as { service?: unknown } | null;
		return access?.service === APP_SERVICE ? null : unavailable();
	} catch {
		return unavailable();
	}
}

const APP_SERVICE = "usage-gauge";

async function refuseUser(cookie: string): Promise<Response | null> {
	const allowedId = process.env.AIDO_ALLOWED_MULTICA_USER_ID;
	const base = process.env.MULTICA_BACKEND_URL;
	if (!allowedId || !base) return unavailable();
	try {
		const response = await fetch(new URL("/api/me", base), {
			headers: { cookie },
			cache: "no-store",
			redirect: "error",
			signal: AbortSignal.timeout(5000),
		});
		if (response.status === 401) return unauthorized();
		if (!response.ok) return unavailable();
		const user = await response.json() as { id?: unknown } | null;
		if (!user?.id) return unavailable();
		return String(user.id) === allowedId ? null : forbidden();
	} catch {
		return unavailable();
	}
}

export async function GET(request: Request) {
	const refusal = await refuse(request);
	if (refusal) return refusal;

	const upstreamUrl = process.env.NEXAI_LLM_LIMIT_UPSTREAM_URL;
	if (upstreamUrl) {
		const upstream = await readUpstreamStatus(upstreamUrl);
		if (upstream) return NextResponse.json(upstream, { headers: { "Cache-Control": "no-store" } });
	}
	const [snapshot, codexStatus, claudeRuntime, geminiQuota, geminiAppQuota] = await Promise.all([
		readJsonSnapshot(process.env.NEXAI_TOKEN_SNAPSHOT_PATH ?? DEFAULT_TOKEN_SNAPSHOT_PATH),
		readJsonSnapshot(process.env.NEXAI_CODEX_STATUS_SNAPSHOT_PATH ?? DEFAULT_CODEX_STATUS_SNAPSHOT_PATH),
		readJsonSnapshot(process.env.NEXAI_CLAUDE_RUNTIME_SNAPSHOT_PATH ?? DEFAULT_CLAUDE_RUNTIME_PATH),
		readJsonSnapshot(process.env.NEXAI_GEMINI_QUOTA_SNAPSHOT_PATH ?? DEFAULT_GEMINI_QUOTA_SNAPSHOT_PATH),
		readJsonSnapshot(process.env.NEXAI_GEMINI_APP_QUOTA_SNAPSHOT_PATH ?? DEFAULT_GEMINI_APP_QUOTA_SNAPSHOT_PATH),
	]);
	const hasRuntime = Object.keys(claudeRuntime).length > 0;
	const claudeObserved = observedAt(hasRuntime ? claudeRuntime : snapshot);
	const claudeFive = nullableNumberFrom(snapshot, ["usage_5h_pct", "five_hour_pct", "five_hour_utilization"]);
	const claudeSeven = nullableNumberFrom(snapshot, ["usage_7d_pct", "seven_day_pct", "seven_day_utilization"]);
	const legacyState = snapshotState(snapshot, observedAt(snapshot));
	const runtimeState = hasRuntime ? snapshotState(claudeRuntime, claudeObserved) : legacyState;
	const claudeState = legacyState === "unavailable" || runtimeState === "unavailable" || claudeFive === null || claudeSeven === null
		? "unavailable" : legacyState === "stale" || runtimeState === "stale" ? "stale" : "available";
	const claudeAvailable = claudeState === "available";
	const codexObserved = observedAt(codexStatus);
	const codexFive = usageFromFreshCodexStatus(codexStatus, ["five_hour_used_pct"], ["five_hour_left_pct"]);
	const codexSeven = usageFromFreshCodexStatus(codexStatus, ["seven_day_used_pct"], ["seven_day_left_pct"]);
	const codexState = codexFive === null || codexSeven === null ? "unavailable" : snapshotState(codexStatus, codexObserved);
	const codexStatusFresh = codexState === "available";
	// 2026-12-09 대표님: Gemini(Antigravity agy usage) 잔량도 채팅 토큰 바에 표시.
	const geminiObserved = observedAt(geminiQuota);
	const geminiFive = usageFromFreshCodexStatus(geminiQuota, ["five_hour_used_pct"], ["five_hour_left_pct"]);
	const geminiSeven = usageFromFreshCodexStatus(geminiQuota, ["seven_day_used_pct"], ["seven_day_left_pct"]);
	const geminiState = geminiFive === null || geminiSeven === null ? "unavailable" : snapshotState(geminiQuota, geminiObserved);
	const geminiFresh = geminiState === "available";
	// Gemini web app has a separate quota from the Antigravity CLI snapshot above.
	const geminiAppObserved = observedAt(geminiAppQuota);
	const geminiAppFive = nullableNumberFrom(geminiAppQuota, ["five_hour_used_pct"]);
	const geminiAppSeven = nullableNumberFrom(geminiAppQuota, ["seven_day_used_pct"]);
	const geminiAppState = geminiAppFive === null || geminiAppSeven === null ? "unavailable" : snapshotState(geminiAppQuota, geminiAppObserved, GEMINI_APP_MAX_AGE_MS);
	const geminiAppFresh = geminiAppState === "available";
	const fiveHourResetsAt = optionalStringFrom(snapshot, ["five_hour_resets_at"]);
	const sevenDayResetsAt = optionalStringFrom(snapshot, ["seven_day_resets_at"]);
	const sonnetResetsAt = optionalStringFrom(snapshot, ["seven_day_sonnet_resets_at"]);
	const weekly = weeklyResetStatus(sevenDayResetsAt);
	const knownClaudeReset = (value: string | undefined) => {
		const reset = resetTimestamp(value);
		return snapshot.invalid !== true && observedAt(snapshot) && reset && Date.parse(reset) > Date.now() ? reset : null;
	};

	return NextResponse.json({
		five_hour_resets_at: claudeAvailable ? resetTimestamp(fiveHourResetsAt) : knownClaudeReset(fiveHourResetsAt),
		seven_day_resets_at: claudeAvailable ? resetTimestamp(sevenDayResetsAt) : knownClaudeReset(sevenDayResetsAt),
		sonnet_resets_at: claudeAvailable ? resetTimestamp(sonnetResetsAt) : knownClaudeReset(sonnetResetsAt),
		gpt_five_resets_at: codexStatusFresh ? resetTimestamp(codexStatus.five_hour_reset_at) : null,
		gpt_seven_resets_at: codexStatusFresh ? resetTimestamp(codexStatus.seven_day_reset_at) : null,
		five_hour_pct: claudeAvailable ? claudeFive : null,
		seven_day_pct: claudeAvailable ? claudeSeven : null,
		sonnet_pct: claudeAvailable ? nullableNumberFrom(snapshot, ["sonnet_pct", "seven_day_sonnet_utilization"]) : null,
		claude_status: claudeState,
		claude_last_observed_at: claudeObserved,
		claude_last_five_hour_pct: hasRuntime ? usageFromFreshCodexStatus(claudeRuntime, [], ["five_hour_left_pct"]) : claudeFive,
		claude_last_seven_day_pct: hasRuntime ? usageFromFreshCodexStatus(claudeRuntime, [], ["seven_day_left_pct"]) : claudeSeven,
		gpt_status: codexState,
		gpt_last_observed_at: codexObserved,
		gpt_five_hour_pct: codexStatusFresh ? codexFive : null,
		gpt_seven_day_pct: codexStatusFresh ? codexSeven : null,
		weekly_progress_pct: numberFrom(snapshot, ["weekly_progress_pct"], weekly.weeklyProgressPct),
		week_day_index: weekly.weekDayIndex,
		reset_label: weekly.resetLabel,
		five_hour_reset_label: formatResetAt(fiveHourResetsAt),
		seven_day_reset_label: formatResetAt(sevenDayResetsAt),
		sonnet_reset_label: formatResetAt(sonnetResetsAt),
		gpt_five_reset_label: codexStatusFresh ? optionalStringFrom(codexStatus, ["five_hour_reset_label"]) ?? "—" : "—",
		gpt_seven_reset_label: codexStatusFresh ? optionalStringFrom(codexStatus, ["seven_day_reset_label"]) ?? "—" : "—",
		gemini_status: geminiState,
		gemini_last_observed_at: geminiObserved,
		gemini_five_hour_pct: geminiFresh ? geminiFive : null,
		gemini_seven_day_pct: geminiFresh ? geminiSeven : null,
		gemini_five_resets_at: geminiFresh ? resetTimestamp(geminiQuota.five_hour_reset_at) : null,
		gemini_seven_resets_at: geminiFresh ? resetTimestamp(geminiQuota.seven_day_reset_at) : null,
		gemini_app_status: geminiAppState,
		gemini_app_last_observed_at: geminiAppObserved,
		gemini_app_five_hour_pct: geminiAppFresh ? geminiAppFive : null,
		gemini_app_seven_day_pct: geminiAppFresh ? geminiAppSeven : null,
		gemini_app_five_resets_at: geminiAppFresh ? resetTimestamp(geminiAppQuota.five_hour_reset_at) : null,
		gemini_app_seven_resets_at: geminiAppFresh ? resetTimestamp(geminiAppQuota.seven_day_reset_at) : null,
		gpt_status_source: codexStatusFresh ? "codex_status_snapshot" : "unavailable",
		updated_at: observedAt(snapshot),
	}, { headers: { "Cache-Control": "no-store" } });
}
