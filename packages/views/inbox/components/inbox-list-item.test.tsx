import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import type { InboxItem } from "@multica/core/types";
import enInbox from "../../locales/en/inbox.json";
import { InboxListItem } from "./inbox-list-item";

// Keep the actual row, label and translations; isolate unrelated avatar and
// workspace lookups so rendering cannot contact a server.
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => null }));
vi.mock("../../issues/components", () => ({
  StatusIcon: () => null,
  PriorityIcon: () => null,
}));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Synthetic actor" }),
}));

function fixture(overrides: Partial<InboxItem>): InboxItem {
  return {
    id: "notice-1", workspace_id: "workspace-1",
    recipient_type: "member", recipient_id: "member-1",
    actor_type: "agent", actor_id: "agent-1",
    type: "new_comment", severity: "info", issue_id: "issue-1",
    title: "Synthetic issue", body: "Synthetic notice body",
    issue_status: null, read: false, archived: false,
    created_at: "2026-12-08T00:00:00Z", details: null,
    ...overrides,
  };
}

describe("realtime inbox row display", () => {
  it("renders a canonical notice and a task failure label", () => {
    const notice = fixture({});
    const failure = fixture({ id: "notice-2", type: "task_failed", title: "Synthetic failed run" });
    const view = (items: InboxItem[]) => (
      <I18nProvider locale="en" resources={{ en: { inbox: enInbox } }}>
        {items.map(item => (
          <InboxListItem key={item.id} item={item} isSelected={false}
            onClick={() => {}} onArchive={() => {}} />
        ))}
      </I18nProvider>
    );
    const { rerender } = render(view([notice]));
    expect(screen.getByText("Synthetic notice body")).toBeVisible();
    rerender(view([notice, failure]));
    expect(screen.getAllByText("Synthetic notice body")).toHaveLength(1);
    expect(screen.getByText("Synthetic failed run")).toBeVisible();
    expect(screen.getByText("Task failed")).toBeVisible();
  });
});
