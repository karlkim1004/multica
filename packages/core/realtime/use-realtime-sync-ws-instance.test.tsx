/**
 * @vitest-environment jsdom
 */
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi, beforeEach } from "vitest";
import { issueKeys } from "../issues/queries";
import { inboxKeys } from "../inbox/queries";
import { agentTaskSnapshotKeys } from "../agents/queries";
import { chatKeys } from "../chat/queries";
import { WSClient } from "../api/ws-client";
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

  it("does not retain workspace task output when no timeline is mounted", () => {
    const ws = createMockWs();
    renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
    const receive = vi.mocked(ws.on).mock.calls.find(([type]) => type === "task:message")![1];
    receive({ task_id: "other", seq: 1 });
    expect(qc.getQueryState(chatKeys.taskMessages("other"))).toBeUndefined();

    const key = chatKeys.taskMessages("seen");
    qc.setQueryData(key, [{ task_id: "seen", seq: 1 }]);
    receive({ task_id: "seen", seq: 2 });
    expect(qc.getQueryData(key)).toHaveLength(1);
    expect(qc.getQueryState(key)?.isInvalidated).toBe(true);
  });

  it("does not let a late response hide missed frames after closing", async () => {
    const ws = createMockWs();
    renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
    const key = chatKeys.taskMessages("closing");
    let finish!: (data: number[]) => void;
    const pending = new Promise<number[]>((resolve) => { finish = resolve; });
    const queryFn = vi.fn().mockReturnValueOnce(pending).mockResolvedValue([1, 2]);
    const open = () => renderHook(
      () => useQuery({ queryKey: key, queryFn, staleTime: Infinity }),
      { wrapper: createWrapper(qc) },
    );
    open().unmount();
    const receive = vi.mocked(ws.on).mock.calls.find(([type]) => type === "task:message")![1];
    receive({ task_id: "closing", seq: 2 });
    finish([1]);
    await waitFor(() => expect(qc.isFetching()).toBe(0));
    const reopened = open();
    await waitFor(() => expect(reopened.result.current.data).toEqual([1, 2]));
    reopened.unmount();
  });

  it("keeps a read-only transcript live only while mounted", () => {
    const ws = createMockWs();
    renderHook(() => useRealtimeSync(ws, stores), { wrapper: createWrapper(qc) });
    const key = chatKeys.taskMessages("open");
    const dialog = renderHook(() => useQuery({ queryKey: key, enabled: false }), {
      wrapper: createWrapper(qc),
    });
    const receive = vi.mocked(ws.on).mock.calls.find(([type]) => type === "task:message")![1];
    for (const seq of [2, 1, 2]) receive({ task_id: "open", seq });
    expect(qc.getQueryData(key)).toEqual([{ task_id: "open", seq: 1 }, { task_id: "open", seq: 2 }]);
    dialog.unmount();
    receive({ task_id: "open", seq: 3 });
    expect(qc.getQueryData(key)).toHaveLength(2);
    expect(qc.getQueryState(key)?.isInvalidated).toBe(true);
  });

  it("converges active issue, inbox and failed-task consumers after a disconnected interval", async () => {
    const sockets: FakeSocket[] = [];
    class FakeSocket {
      onopen?: () => void;
      onclose?: () => void;
      onmessage?: (event: { data: string }) => void;
      constructor() { sockets.push(this); }
      close() {}
      send() {}
      frame(type: string, payload: unknown = {}) {
        this.onmessage?.({ data: JSON.stringify({ type, payload }) });
      }
    }
    vi.stubGlobal("WebSocket", FakeSocket);
    const ws = new WSClient("ws://example.test/ws");
    ws.setAuth("synthetic-token", "test-ws");
    let issue = { id: "issue-1", status: "todo" };
    let inbox: { id: string; body: string; recipient_id: string }[] = [];
    let inboxFetches = 0;
    let tasks = [{ id: "task-1", status: "running" }];
    const { result, unmount } = renderHook(() => {
      useRealtimeSync(ws, stores);
      const detail = useQuery({ queryKey: issueKeys.detail("ws-1", issue.id), queryFn: async () => issue, staleTime: Infinity });
      const list = useQuery({ queryKey: issueKeys.listSorted("ws-1"), queryFn: async () => [issue], staleTime: Infinity });
      const notices = useQuery({
        queryKey: inboxKeys.list("ws-1"),
        queryFn: async () => {
          inboxFetches += 1;
          return inbox;
        },
        staleTime: Infinity,
      });
      const taskList = useQuery({ queryKey: issueKeys.tasks(issue.id), queryFn: async () => tasks, staleTime: Infinity });
      return { detail: detail.data, list: list.data, notices: notices.data, tasks: taskList.data };
    }, { wrapper: createWrapper(qc) });
    try {
      ws.connect();
      sockets[0]!.frame("auth_ack");
      await waitFor(() => expect(result.current).toEqual({ detail: issue, list: [issue], notices: [], tasks }));
      vi.useFakeTimers();
      sockets[0]!.onclose?.();
      issue = { ...issue, status: "in_progress" };
      inbox = [{ id: "notice-1", body: "synthetic update", recipient_id: "u1" }];
      vi.advanceTimersByTime(2999);
      expect(sockets).toHaveLength(1);
      expect(result.current.detail?.status).toBe("todo");
      vi.advanceTimersByTime(1);
      expect(sockets).toHaveLength(2);
      expect(result.current.notices).toEqual([]);
      vi.useRealTimers();
      await act(async () => sockets[1]!.frame("auth_ack"));
      await waitFor(() => expect(result.current).toEqual({ detail: issue, list: [issue], notices: inbox, tasks }));
      // A complete inbox:new payload updates the active cache directly; it
      // must not refetch the full inbox list, even when the same frame repeats.
      const focus = vi.spyOn(document, "hasFocus").mockReturnValue(true);
      try {
        const notice = { id: "notice-2", workspace_id: "ws-1", recipient_type: "member", recipient_id: "u1", body: "synthetic notice" };
        inbox = [notice, ...inbox];
        const fetchesBeforeNewItem = inboxFetches;
        await act(async () => {
          sockets[1]!.frame("inbox:new", { item: notice });
          sockets[1]!.frame("inbox:new", { item: notice });
        });
        await waitFor(() => expect(result.current.notices).toEqual(inbox));
        expect(inboxFetches).toBe(fetchesBeforeNewItem);
      } finally {
        focus.mockRestore();
      }
      tasks = [{ id: "task-1", status: "failed" }];
      await act(async () => sockets[1]!.frame("task:failed", { task_id: "task-1" }));
      await waitFor(() => expect(result.current.tasks).toEqual(tasks));
    } finally {
      unmount();
      ws.disconnect();
      vi.useRealTimers();
      vi.unstubAllGlobals();
      qc.clear();
    }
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
