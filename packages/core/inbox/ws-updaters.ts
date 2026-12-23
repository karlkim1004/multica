import type { QueryClient } from "@tanstack/react-query";
import { inboxKeys } from "./queries";
import type { InboxItem, IssueStatus } from "../types";

export function onInboxNew(
  qc: QueryClient,
  wsId: string,
  item: InboxItem,
) {
  // The event already carries the complete row. Patch a loaded inbox instead
  // of downloading the user's entire history for every notification.
  const listKey = inboxKeys.list(wsId);
  const listState = qc.getQueryState(listKey);
  if (listState?.isInvalidated || listState?.fetchStatus === "fetching") {
    // An invalidated inactive list must stay stale until it is opened again.
    // A fetching list may be answered by a request that started before this
    // event; refetch so that response cannot permanently omit the new item.
    onInboxInvalidate(qc, wsId);
  } else {
    qc.setQueryData<InboxItem[]>(listKey, (old) => {
      if (!old) return old;
      const next = [item, ...old.filter((current) => current.id !== item.id)];
      return next.sort(
        (a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime(),
      );
    });
  }
  qc.invalidateQueries({ queryKey: inboxKeys.unreadCount(wsId) });
}

export function onInboxIssueStatusChanged(
  qc: QueryClient,
  wsId: string,
  issueId: string,
  status: IssueStatus,
) {
  qc.setQueryData<InboxItem[]>(inboxKeys.list(wsId), (old) =>
    old?.map((i) =>
      i.issue_id === issueId ? { ...i, issue_status: status } : i,
    ),
  );
}

// Mirrors the DB-level ON DELETE CASCADE on inbox_item.issue_id: when an issue
// is deleted, all inbox items that referenced it are gone server-side, so drop
// them from the cache too.
export function onInboxIssueDeleted(
  qc: QueryClient,
  wsId: string,
  issueId: string,
) {
  qc.setQueryData<InboxItem[]>(inboxKeys.list(wsId), (old) =>
    old?.filter((i) => i.issue_id !== issueId),
  );
  qc.invalidateQueries({ queryKey: inboxKeys.unreadCount(wsId) });
}

export function onInboxInvalidate(qc: QueryClient, wsId: string) {
  qc.invalidateQueries({ queryKey: inboxKeys.all(wsId) });
}
