/**
 * @vitest-environment jsdom
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi, beforeEach } from "vitest";
import { issueKeys } from "../issues/queries";
import { inboxKeys } from "../inbox/queries";
import { agentTaskSnapshotKeys } from "../agents/queries";
import { chatKeys } from "../chat/queries";
import type { WSClient } from "../api/ws-client";
import { useRealtimeSync, type RealtimeSyncStores } from "./use-realtime-sync";

vi.mock("../platform/workspace-storage", () => ({
  getCurrentWsId: () => "ws-1",
  getCurrentSlug: () => "test-ws",
}));

vi.mock("../paths", () => ({
  useHasOnboarded: () => true,
  resolvePostAuthDestination: () => "/",
}));

function createMockWs(): WSClient {
  return {
    on: vi.fn(() => () => {}),
    onAny: vi.fn(() => () => {}),
    onReconnect: vi.fn(() => () => {}),
  } as unknown as WSClient;
}

function createStores(): RealtimeSyncStores {
  return {
    authStore: Object.assign(() => ({}), {
      getState: () => ({ user: { id: "u1" } }),
      subscribe: () => () => {},
      setState: () => {},
      destroy: () => {},
    }),
  } as unknown as RealtimeSyncStores;
}

function createWrapper(qc: QueryClient) {
  // Named function (not arrow) so react/display-name lint rule passes —
  // anonymous render-fn components break that rule even in test files.
  return function Wrapper({ children }: { children: ReactNode }) {
    return <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
  };
}

describe("useRealtimeSync — ws instance change", () => {
  let qc: QueryClient;
  let stores: RealtimeSyncStores;
  let invalidateSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    stores = createStores();
    invalidateSpy = vi.spyOn(qc, "invalidateQueries");
  });

  it("recovers missed issue and inbox state on authenticated reconnect", async () => {
    const ws = createMockWs();
    renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
    const reconnect = vi.mocked(ws.onReconnect).mock.calls[0]?.[0];
    expect(reconnect).toBeDefined();
    await reconnect?.();
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: issueKeys.all("ws-1") });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: inboxKeys.all("ws-1") });
  });

  it("coalesces task lifecycle frames and refreshes the failed-task display source", () => {
    vi.useFakeTimers();
    try {
      const ws = createMockWs();
      renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
      const handle = vi.mocked(ws.onAny).mock.calls[0]?.[0];
      expect(handle).toBeDefined();
      for (const type of ["task:queued", "task:dispatch", "task:running", "task:waiting_local_directory",
        "task:progress", "task:completed", "task:cancelled", "task:failed"] as const) {
        handle?.({ type, payload: {} });
      }
      expect(invalidateSpy).not.toHaveBeenCalled();
      vi.advanceTimersByTime(100);
      expect(invalidateSpy.mock.calls.filter(([arg]: [{ queryKey?: unknown }, ...unknown[]]) =>
        JSON.stringify(arg?.queryKey) === JSON.stringify(agentTaskSnapshotKeys.list("ws-1")))).toHaveLength(1);
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: issueKeys.tasksAll() });
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not regress an inbox status when a newer issue frame was already applied", () => {
    const ws = createMockWs();
    const issue = { id: "issue-1", workspace_id: "ws-1", status: "todo", updated_at: "2026-01-01T00:00:00Z" };
    qc.setQueryData(issueKeys.detail("ws-1", issue.id), issue);
    qc.setQueryData(inboxKeys.list("ws-1"), [{ id: "item-1", issue_id: issue.id, issue_status: "todo" }]);
    renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
    const handle = vi.mocked(ws.on).mock.calls.find(([type]) => type === "issue:updated")?.[1];
    expect(handle).toBeDefined();
    handle?.({ issue: { ...issue, status: "in_progress", updated_at: "2026-01-02T00:00:00Z" } });
    handle?.({ issue });
    expect(qc.getQueryData(inboxKeys.list("ws-1"))).toEqual([
      { id: "item-1", issue_id: issue.id, issue_status: "in_progress" },
    ]);
  });

  it("ignores inbox frames addressed to another recipient", async () => {
    const ws = createMockWs();
    renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
    const handlers = vi.mocked(ws.on).mock.calls;
    const handler = handlers.find(([event]) => event === "inbox:new")?.[1];
    expect(handler).toBeDefined();
    await handler?.({ item: { id: "other", workspace_id: "ws-1", recipient_type: "member", recipient_id: "other-user" } });
    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it("skips invalidation on first non-null ws instance", () => {
    const ws = createMockWs();
    renderHook(() => useRealtimeSync(ws, stores), {
      wrapper: createWrapper(qc),
    });

    // The main effect calls invalidateQueries for its own setup, but the
    // ws-instance-change effect should NOT have fired invalidation.
    // The only invalidateQueries calls should come from the main effect's
    // event handlers, not from the instance-change effect.
    // We verify by checking that no call was made with workspaceKeys.list()
    // pattern from the instance-change path (it logs a specific message).
    // Simpler: count calls — first mount with a ws should not trigger the
    // workspace-scoped bulk invalidation.
    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it("does not invalidate when ws goes from instance to null", () => {
    const ws1 = createMockWs();
    const { rerender } = renderHook(
      ({ ws }) => useRealtimeSync(ws, stores),
      { initialProps: { ws: ws1 as WSClient | null }, wrapper: createWrapper(qc) },
    );

    invalidateSpy.mockClear();
    rerender({ ws: null });

    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it("invalidates exactly once when a new ws instance appears after null gap", () => {
    const ws1 = createMockWs();
    const { rerender } = renderHook(
      ({ ws }) => useRealtimeSync(ws, stores),
      { initialProps: { ws: ws1 as WSClient | null }, wrapper: createWrapper(qc) },
    );

    // Simulate workspace switch: ws -> null -> new ws
    invalidateSpy.mockClear();
    rerender({ ws: null });
    expect(invalidateSpy).not.toHaveBeenCalled();

    const ws2 = createMockWs();
    rerender({ ws: ws2 });

    // Should have called invalidateQueries for all workspace-scoped keys
    // (15 workspace-scoped + 6 per-issue prefixes + 4 per-session chat
    // prefixes + 1 workspaceKeys.list() = 26 calls)
    expect(invalidateSpy).toHaveBeenCalledTimes(26);
  });

  it("does not re-invalidate when rerendered with the same ws instance", () => {
    const ws1 = createMockWs();
    const { rerender } = renderHook(
      ({ ws }) => useRealtimeSync(ws, stores),
      { initialProps: { ws: ws1 as WSClient | null }, wrapper: createWrapper(qc) },
    );

    invalidateSpy.mockClear();
    // Rerender with same instance
    rerender({ ws: ws1 });

    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it("invalidates chat, pins, labels, and invitations queries on ws instance change", () => {
    const ws1 = createMockWs();
    const { rerender } = renderHook(
      ({ ws }) => useRealtimeSync(ws, stores),
      { initialProps: { ws: ws1 as WSClient | null }, wrapper: createWrapper(qc) },
    );

    invalidateSpy.mockClear();
    rerender({ ws: null });

    const ws2 = createMockWs();
    rerender({ ws: ws2 });

    const calls = invalidateSpy.mock.calls.map((call: [{ queryKey?: unknown }, ...unknown[]]) => call[0].queryKey);
    expect(calls).toContainEqual(["chat", "ws-1"]);
    expect(calls).toContainEqual(["labels", "ws-1"]);
    expect(calls).toContainEqual(["workspaces", "ws-1", "invitations"]);
  });

  it("invalidates per-issue caches (no wsId in key) on ws instance change", () => {
    // These keys are not under the ["issues", wsId] prefix, so they need
    // their own invalidation on recovery — otherwise events missed while
    // disconnected leave them stale forever (staleTime: Infinity, #3953).
    const ws1 = createMockWs();
    const { rerender } = renderHook(
      ({ ws }) => useRealtimeSync(ws, stores),
      { initialProps: { ws: ws1 as WSClient | null }, wrapper: createWrapper(qc) },
    );

    invalidateSpy.mockClear();
    rerender({ ws: null });

    const ws2 = createMockWs();
    rerender({ ws: ws2 });

    const calls = invalidateSpy.mock.calls.map((call: [{ queryKey?: unknown }, ...unknown[]]) => call[0].queryKey);
    expect(calls).toContainEqual(["issues", "timeline"]);
    expect(calls).toContainEqual(["issues", "reactions"]);
    expect(calls).toContainEqual(["issues", "subscribers"]);
    expect(calls).toContainEqual(["issues", "usage"]);
    expect(calls).toContainEqual(["issues", "attachments"]);
    expect(calls).toContainEqual(["issues", "tasks"]);
  });

  it("invalidates per-session chat caches (no wsId in key) on ws instance change", () => {
    // chatKeys.messages/messagesPage/pendingTask/taskMessages are keyed by
    // sessionId/taskId, not wsId, so they sit outside the ["chat", wsId]
    // prefix above. A WS lifecycle event (chat:message/chat:done/task:failed)
    // missed while disconnected leaves the active session's messages and
    // pending-task stale forever (staleTime: Infinity) — the chat screen
    // stays stuck on "실행 중" until a full reload. messagesPage is the
    // infinite-query cache chat-window.tsx actually renders the transcript
    // from, so without it the "실행 중" flag clears but the messages
    // themselves stay stale. Recovering all four on reconnect closes that
    // gap (NEX-715).
    const ws1 = createMockWs();
    const { rerender } = renderHook(
      ({ ws }) => useRealtimeSync(ws, stores),
      { initialProps: { ws: ws1 as WSClient | null }, wrapper: createWrapper(qc) },
    );

    invalidateSpy.mockClear();
    rerender({ ws: null });

    const ws2 = createMockWs();
    rerender({ ws: ws2 });

    const calls = invalidateSpy.mock.calls.map((call: [{ queryKey?: unknown }, ...unknown[]]) => call[0].queryKey);
    expect(calls).toContainEqual(["chat", "messages"]);
    expect(calls).toContainEqual(["chat", "messages-page"]);
    expect(calls).toContainEqual(["chat", "pending-task"]);
    expect(calls).toContainEqual(["task-messages"]);
  });
});


describe("assistant report events", () => {
  it("refreshes messages and unread sessions without clearing a running task", () => {
    const qc = new QueryClient();
    const ws = createMockWs();
    qc.setQueryData(chatKeys.pendingTask("session-1"), { task_id: "running-user-task", status: "running" });
    const invalidate = vi.spyOn(qc, "invalidateQueries");
    renderHook(() => useRealtimeSync(ws, createStores()), { wrapper: createWrapper(qc) });
    const handler = vi.mocked(ws.on).mock.calls.find(([name]) => name === "chat:message")?.[1];
    expect(handler).toBeDefined();
    handler?.({ chat_session_id: "session-1", role: "assistant", content: "scheduled report" });
    expect(qc.getQueryData(chatKeys.pendingTask("session-1"))).toEqual({ task_id: "running-user-task", status: "running" });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: chatKeys.sessions("ws-1") });
  });
});
