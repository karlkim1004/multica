import { useQuery } from "@tanstack/react-query";
import { inboxUnreadCountOptions } from "@/data/queries/inbox";
import { chatSessionsOptions } from "@/data/queries/chat";

/**
 * Unread inbox count, aligned with what the inbox list renders: archived
 * items dropped, then deduplicated by issue (one entry per issue), then
 * filtered to unread. Same definition as web's sidebar badge.
 */
export function useInboxUnreadCount(wsId: string | null | undefined): number {
  const { data } = useQuery({
    ...inboxUnreadCountOptions(wsId ?? null),
    select: (summary) => summary.count,
  });
  return data ?? 0;
}

/**
 * Number of chat sessions that have at least one unread assistant reply.
 * Matches web ChatFab's `sessions.filter(s => s.has_unread).length` — this
 * is a session count, not a message count.
 */
export function useChatUnreadSessionCount(
  wsId: string | null | undefined,
): number {
  const { data } = useQuery({
    ...chatSessionsOptions(wsId ?? null),
    select: (sessions) => sessions.filter((s) => s.has_unread).length,
  });
  return data ?? 0;
}
