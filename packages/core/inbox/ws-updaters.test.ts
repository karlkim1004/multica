import { describe, it, expect } from "vitest";
import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { onInboxIssueDeleted, onInboxIssueStatusChanged, onInboxNew } from "./ws-updaters";
import { inboxKeys } from "./queries";
import type { InboxItem } from "../types";

const wsId = "ws-1";

function makeItem(
  id: string,
  issueId: string | null,
  overrides: Partial<InboxItem> = {},
): InboxItem {
  return {
    id,
    workspace_id: wsId,
    recipient_type: "member",
    recipient_id: "user-1",
    actor_type: null,
    actor_id: null,
    type: "mentioned",
    severity: "info",
    issue_id: issueId,
    title: `item ${id}`,
    body: null,
    issue_status: null,
    read: false,
    archived: false,
    created_at: "2025-01-01T00:00:00Z",
    details: null,
    ...overrides,
  };
}

describe("onInboxNew", () => {
  it("upserts the event row into a loaded list and refreshes only the count", () => {
    const qc = new QueryClient();
    const existing = makeItem("i1", "issue-a", { created_at: "2025-01-01T00:00:00Z" });
    const incoming = makeItem("i2", "issue-b", { created_at: "2025-01-02T00:00:00Z" });
    qc.setQueryData<InboxItem[]>(inboxKeys.list(wsId), [existing]);
    qc.setQueryData(inboxKeys.unreadCount(wsId), { count: 1 });

    onInboxNew(qc, wsId, incoming);

    expect(qc.getQueryData<InboxItem[]>(inboxKeys.list(wsId))?.map((item) => item.id)).toEqual(["i2", "i1"]);
    expect(qc.getQueryState(inboxKeys.list(wsId))?.isInvalidated).toBe(false);
    expect(qc.getQueryState(inboxKeys.unreadCount(wsId))?.isInvalidated).toBe(true);
  });

  it("does not create a list cache when no inbox view has loaded", () => {
    const qc = new QueryClient();
    onInboxNew(qc, wsId, makeItem("i1", "issue-a"));
    expect(qc.getQueryData(inboxKeys.list(wsId))).toBeUndefined();
  });

  it("keeps an inactive invalidated list stale until it is fetched again", async () => {
    const qc = new QueryClient();
    const key = inboxKeys.list(wsId);
    const existing = makeItem("i1", "issue-a");
    qc.setQueryData<InboxItem[]>(key, [existing]);
    await qc.invalidateQueries({ queryKey: key, refetchType: "none" });

    onInboxNew(qc, wsId, makeItem("i2", "issue-b"));

    expect(qc.getQueryData<InboxItem[]>(key)).toEqual([existing]);
    expect(qc.getQueryState(key)?.isInvalidated).toBe(true);
  });

  it("refetches a list already in flight so its older response cannot drop the event", async () => {
    const qc = new QueryClient();
    const key = inboxKeys.list(wsId);
    const existing = makeItem("i1", "issue-a");
    const incoming = makeItem("i2", "issue-b");
    qc.setQueryData<InboxItem[]>(key, [existing]);
    let resolveFirst: ((items: InboxItem[]) => void) | undefined;
    let fetches = 0;
    const observer = new QueryObserver(qc, {
      queryKey: key,
      queryFn: () => {
        fetches += 1;
        if (fetches === 1) return new Promise<InboxItem[]>((resolve) => { resolveFirst = resolve; });
        return Promise.resolve([incoming, existing]);
      },
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => undefined);
    const firstFetch = observer.refetch();

    expect(qc.getQueryState(key)?.fetchStatus).toBe("fetching");
    onInboxNew(qc, wsId, incoming);

    await expect.poll(() => qc.getQueryData<InboxItem[]>(key)).toEqual([incoming, existing]);
    expect(fetches).toBe(2);
    resolveFirst?.([existing]);
    await firstFetch;
    expect(qc.getQueryData<InboxItem[]>(key)).toEqual([incoming, existing]);
    unsubscribe();
  });
});

describe("onInboxIssueDeleted", () => {
  it("removes all inbox items referencing the deleted issue", () => {
    const qc = new QueryClient();
    const items = [
      makeItem("i1", "issue-a"),
      makeItem("i2", "issue-a"),
      makeItem("i3", "issue-b"),
      makeItem("i4", null),
    ];
    qc.setQueryData<InboxItem[]>(inboxKeys.list(wsId), items);

    onInboxIssueDeleted(qc, wsId, "issue-a");

    const after = qc.getQueryData<InboxItem[]>(inboxKeys.list(wsId));
    expect(after?.map((i) => i.id)).toEqual(["i3", "i4"]);
  });

  it("is a no-op when the inbox cache is empty", () => {
    const qc = new QueryClient();
    expect(() => onInboxIssueDeleted(qc, wsId, "issue-a")).not.toThrow();
    expect(qc.getQueryData<InboxItem[]>(inboxKeys.list(wsId))).toBeUndefined();
  });
});

describe("onInboxIssueStatusChanged", () => {
  it("updates issue_status only for items referencing the issue", () => {
    const qc = new QueryClient();
    const items = [
      makeItem("i1", "issue-a", { issue_status: "todo" }),
      makeItem("i2", "issue-b", { issue_status: "todo" }),
    ];
    qc.setQueryData<InboxItem[]>(inboxKeys.list(wsId), items);

    onInboxIssueStatusChanged(qc, wsId, "issue-a", "done");

    const after = qc.getQueryData<InboxItem[]>(inboxKeys.list(wsId));
    expect(after?.find((i) => i.id === "i1")?.issue_status).toBe("done");
    expect(after?.find((i) => i.id === "i2")?.issue_status).toBe("todo");
  });
});
