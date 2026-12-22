import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "../data/api";
import {
  inboxKeys,
  inboxListOptions,
  inboxUnreadCountOptions,
} from "../data/queries/inbox";
import { InboxUnreadCountSchema } from "../data/schemas";
import { parseWithFallback } from "./parse-response";

vi.mock("../data/api", () => ({
  api: {
    listInbox: vi.fn(async () => []),
    getInboxUnreadCount: vi.fn(async () => ({ count: 2 })),
  },
}));

afterEach(() => vi.restoreAllMocks());

describe("mobile inbox requests", () => {
  it("refreshes only the badge when the inbox tab is inactive", async () => {
    const client = new QueryClient();
    const wsId = "workspace-1";
    const list = new QueryObserver(client, inboxListOptions(wsId, true));
    const badge = new QueryObserver(client, inboxUnreadCountOptions(wsId));
    const unsubscribeList = list.subscribe(() => {});
    const unsubscribeBadge = badge.subscribe(() => {});

    try {
      await vi.waitFor(() => {
        expect(list.getCurrentResult().isSuccess).toBe(true);
        expect(badge.getCurrentResult().data).toEqual({ count: 2 });
      });

      list.setOptions(inboxListOptions(wsId, false));
      await client.invalidateQueries({ queryKey: inboxKeys.all(wsId) });

      expect(api.listInbox).toHaveBeenCalledTimes(1);
      expect(api.getInboxUnreadCount).toHaveBeenCalledTimes(2);

      list.setOptions(inboxListOptions(wsId, true));
      await vi.waitFor(() => expect(api.listInbox).toHaveBeenCalledTimes(2));
    } finally {
      unsubscribeList();
      unsubscribeBadge();
      client.clear();
    }
  });

  it("falls back to zero when the unread count response is malformed", () => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
    expect(
      parseWithFallback({ count: "2" }, InboxUnreadCountSchema, { count: 0 }, {
        endpoint: "/api/inbox/unread-count?grouped=true",
      }),
    ).toEqual({ count: 0 });
  });
});
