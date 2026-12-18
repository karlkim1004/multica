import { cloneElement, type ReactElement, type ReactNode } from "react";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@multica/core/api";
import { AppSidebar } from "./app-sidebar";
import editorMessages from "../locales/en/editor.json";
import layoutMessages from "../locales/en/layout.json";

const { detail, deletePin, fetchQuery, navPush, openPreview, pins, workspace } = vi.hoisted(() => ({
  detail: { current: { isPending: false, isError: false, data: null as unknown, error: null as unknown } },
  deletePin: vi.fn(),
  fetchQuery: vi.fn(),
  // Shared across tests so the mocked AppLink below can report clicks the
  // same way the real one calls useNavigation().push(href) on click.
  navPush: vi.fn(),
  openPreview: vi.fn(),
  pins: {
    current: [
      {
        id: "pin-1",
        workspace_id: "ws-1",
        user_id: "user-1",
        item_type: "issue" as const,
        item_id: "issue-1",
        position: 0,
        created_at: "2026-05-06T00:00:00Z",
      },
    ],
  },
  workspace: {
    current: { id: "ws-1", name: "Acme", slug: "acme", avatar_url: null as string | null },
  },
}));

vi.mock("@dnd-kit/core", () => ({
  DndContext: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  PointerSensor: vi.fn(),
  closestCenter: vi.fn(),
  useSensor: vi.fn(),
  useSensors: vi.fn(),
}));
vi.mock("@dnd-kit/sortable", () => ({
  SortableContext: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  useSortable: () => ({ attributes: {}, listeners: {}, setNodeRef: vi.fn() }),
  verticalListSortingStrategy: vi.fn(),
}));
vi.mock("@dnd-kit/utilities", () => ({ CSS: { Transform: { toString: () => undefined } } }));
vi.mock("@multica/ui/components/ui/sidebar", () => ({
  Sidebar: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarContent: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarFooter: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarGroup: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarGroupContent: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarGroupLabel: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarHeader: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarMenu: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  // The real SidebarMenuButton is a Base UI `render`-prop component: it
  // merges its own `children`/`onClick` into whatever element `render`
  // supplies (here, always an <AppLink>). Dropping `render` and rendering
  // a plain <button> — the previous version of this mock — silently
  // discarded every nav item's <a href> and click handler, so href/click
  // assertions against real nav items (not just the ad-hoc PinRow) had no
  // DOM to find (NEX-1040 validator FAIL: menu click test).
  SidebarMenuButton: ({
    children,
    render,
    onClick,
  }: {
    children: ReactNode;
    render?: ReactElement<{ onClick?: React.MouseEventHandler }>;
    onClick?: React.MouseEventHandler;
  }) =>
    render ? (
      cloneElement(render, { onClick: onClick ?? render.props.onClick }, children)
    ) : (
      <button type="button" onClick={onClick}>
        {children}
      </button>
    ),
  SidebarMenuItem: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  SidebarRail: () => null,
}));
vi.mock("@multica/ui/components/ui/dropdown-menu", () => ({
  DropdownMenu: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  DropdownMenuContent: () => null,
  DropdownMenuGroup: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  DropdownMenuItem: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  DropdownMenuLabel: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  DropdownMenuSeparator: () => null,
  DropdownMenuTrigger: ({ render }: { render: React.ReactNode }) => <>{render}</>,
}));
vi.mock("@multica/ui/components/ui/collapsible", () => ({
  Collapsible: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  CollapsibleContent: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  CollapsibleTrigger: () => <button type="button" />,
}));
vi.mock("@multica/ui/components/ui/tooltip", () => ({
  Tooltip: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  TooltipContent: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  TooltipTrigger: ({ children }: { children: React.ReactNode }) => <button type="button">{children}</button>,
}));
vi.mock("../i18n", () => ({
  useT: (namespace: keyof typeof messages) => ({
    t: (select: (resource: (typeof messages)[keyof typeof messages]) => string) =>
      select(messages[namespace]),
  }),
}));

const messages = { editor: editorMessages, layout: layoutMessages };

vi.mock("../editor/attachment-preview-modal", () => ({
  useAttachmentPreview: () => ({ open: openPreview, modal: null }),
}));
vi.mock("./help-launcher", () => ({ HelpLauncher: () => null }));
vi.mock("../auth", () => ({ useLogout: () => vi.fn() }));
vi.mock("../issues/components/status-icon", () => ({ StatusIcon: () => <span /> }));
vi.mock("../navigation", () => ({
  // Mirrors the real AppLink's click contract (preventDefault + push(href))
  // so a fireEvent.click in this file's tests is a meaningful proxy for
  // "clicking this nav item navigates" without pulling in the full
  // NavigationProvider stack.
  AppLink: ({
    children,
    href,
    onClick,
  }: {
    children: React.ReactNode;
    href: string;
    onClick?: React.MouseEventHandler;
  }) => (
    <a
      href={href}
      onClick={(event) => {
        event.preventDefault();
        onClick?.(event);
        navPush(href);
      }}
    >
      {children}
    </a>
  ),
  useNavigation: () => ({ pathname: "/acme/issues", push: navPush }),
}));
vi.mock("../projects/components/project-icon", () => ({ ProjectIcon: () => <span /> }));
vi.mock("../workspace/workspace-avatar", () => ({
  WorkspaceAvatar: ({
    name,
    avatarUrl,
    size,
    className,
  }: {
    name: string;
    avatarUrl?: string | null;
    size?: string;
    className?: string;
  }) => (
    <img
      alt={name}
      className={className}
      data-avatar-url={avatarUrl ?? ""}
      data-avatar-size={size ?? "sm"}
    />
  ),
}));
vi.mock("@multica/ui/components/common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));

vi.mock("@multica/core/auth", () => ({
  useAuthStore: (selector: (state: { user: { id: string } }) => unknown) => selector({ user: { id: "user-1" } }),
}));
vi.mock("@multica/core/paths", () => ({
  paths: { workspace: (slug: string) => ({
    issues: () => `/${slug}/issues`,
    attachmentPreview: (id: string) => `/${slug}/attachments/${id}/preview`,
  }) },
  useCurrentWorkspace: () => workspace.current,
  useWorkspacePaths: () => ({
    inbox: () => "/acme/inbox",
    myIssues: () => "/acme/my-issues",
    office: () => "/acme/office",
    issues: () => "/acme/issues",
    projects: () => "/acme/projects",
    autopilots: () => "/acme/autopilots",
    agents: () => "/acme/agents",
    squads: () => "/acme/squads",
    usage: () => "/acme/usage",
    runtimes: () => "/acme/runtimes",
    skills: () => "/acme/skills",
    settings: () => "/acme/settings",
    issueDetail: (id: string) => `/acme/issues/${id}`,
    projectDetail: (id: string) => `/acme/projects/${id}`,
  }),
}));
vi.mock("@multica/core/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@multica/core/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      getBaseUrl: () => "http://127.0.0.1:8080",
    },
  };
});
vi.mock("@multica/core/inbox/queries", () => ({ deduplicateInboxItems: (items: unknown[]) => items, inboxKeys: { list: () => ["inbox"] } }));
vi.mock("@multica/core/issues/queries", () => ({
  issueAttachmentsOptions: (id: string) => ({ queryKey: ["attachments", id] }),
  issueDetailOptions: () => ({ queryKey: ["issue"] }),
}));
vi.mock("@multica/core/issues/stores/create-mode-store", () => ({
  useCreateModeStore: { getState: () => ({ lastMode: "agent" }) },
  openCreateIssueWithPreference: vi.fn(),
}));
vi.mock("@multica/core/issues/stores/draft-store", () => ({ useIssueDraftStore: () => false }));
vi.mock("@multica/core/modals", () => ({ useModalStore: { getState: () => ({ modal: null, open: vi.fn() }) } }));
vi.mock("@multica/core/pins/mutations", () => ({ useDeletePin: () => ({ mutate: deletePin }), useReorderPins: () => ({ mutate: vi.fn() }) }));
vi.mock("@multica/core/pins/queries", () => ({ pinListOptions: () => ({ queryKey: ["pins"] }) }));
vi.mock("@multica/core/projects/queries", () => ({ projectDetailOptions: () => ({ queryKey: ["project"] }) }));
vi.mock("@multica/core/runtimes/hooks", () => ({ useMyRuntimesNeedUpdate: () => false }));
vi.mock("@multica/core/workspace/queries", () => ({
  myInvitationListOptions: () => ({ queryKey: ["invitations"] }),
  workspaceKeys: { myInvitations: () => ["invitations"] },
  workspaceListOptions: () => ({ queryKey: ["workspaces"] }),
}));
vi.mock("@tanstack/react-query", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@tanstack/react-query")>();
  const client = new actual.QueryClient();
  return {
    ...actual,
    useMutation: (options: Parameters<typeof actual.useMutation>[0]) => actual.useMutation(options, client),
    useQuery: ({ queryKey }: { queryKey: readonly unknown[] }) => {
      if (queryKey[0] === "pins") return { data: pins.current };
      if (queryKey[0] === "issue") return detail.current;
      return { data: [] };
    },
    useQueryClient: () => ({ fetchQuery, invalidateQueries: vi.fn() }),
  };
});

describe("PinRow", () => {
  beforeEach(() => {
    deletePin.mockReset();
    detail.current = { isPending: false, isError: false, data: null, error: null };
    workspace.current = { id: "ws-1", name: "Acme", slug: "acme", avatar_url: null };
  });

  it("unpins missing details", async () => {
    detail.current = { isPending: false, isError: true, data: null, error: new ApiError("missing", 404, "Not Found") };
    render(<AppSidebar />);
    await waitFor(() => expect(deletePin).toHaveBeenCalledTimes(1));
  });

  it("ignores non-404 errors", async () => {
    detail.current = { isPending: false, isError: true, data: null, error: new ApiError("error", 500, "Server Error") };
    render(<AppSidebar />);
    await waitFor(() => expect(deletePin).not.toHaveBeenCalled());
  });

  it("renders loaded details", async () => {
    detail.current = { isPending: false, isError: false, data: { identifier: "MUL-123", title: "Keep this pin", status: "todo" }, error: null };
    render(<AppSidebar />);
    expect(await screen.findByText("MUL-123 Keep this pin")).toBeInTheDocument();
  });

  it("renders only the enlarged uploaded NexAI logo without a duplicate wordmark", () => {
    workspace.current = { id: "ws-1", name: "NexAI", slug: "nexai", avatar_url: "/uploads/workspace-logo.png" };
    render(<AppSidebar />);

    const icon = document.querySelector("[data-acceptance='nexai-nt-icon']");
    const wordmark = document.querySelector("[data-acceptance='nexai-wordmark']");
    const logo = icon?.querySelector("img");

    expect(icon).toBeTruthy();
    expect(logo).toHaveAttribute("data-avatar-url", "/uploads/workspace-logo.png");
    expect(logo).toHaveAttribute("data-avatar-size", "xl");
    expect(logo).toHaveClass("h-12");
    expect(wordmark).toHaveClass("opacity-0");
    expect(wordmark?.textContent).toBe("NexAI");
  });
});

// NEX-1040 validator FAIL: the shared sidebar (rendered by both web and
// desktop, see apps/desktop/src/renderer/src/components/desktop-layout.tsx)
// links to /office, but nothing proved the link was in the right place or
// that clicking it actually navigates. This is that proof at the shared
// component level; the desktop-side route registration itself is asserted
// in apps/desktop/src/renderer/src/routes.test.tsx.
describe("Office nav item", () => {
  beforeEach(() => {
    navPush.mockReset();
    detail.current = { isPending: false, isError: false, data: null, error: null };
    workspace.current = { id: "ws-1", name: "Acme", slug: "acme", avatar_url: null };
  });

  it("sits directly above Issues in the workspace nav", () => {
    render(<AppSidebar />);
    const links = screen
      .getAllByRole("link")
      .map((el) => el.getAttribute("href"))
      .filter((href): href is string => href === "/acme/office" || href === "/acme/issues");

    expect(links).toEqual(["/acme/office", "/acme/issues"]);
  });

  it("clicking the Office link navigates to /acme/office", () => {
    render(<AppSidebar />);
    const officeLink = document.querySelector('a[href="/acme/office"]');
    expect(officeLink).toBeTruthy();

    fireEvent.click(officeLink!);

    expect(navPush).toHaveBeenCalledWith("/acme/office");
  });
});

describe("SEO Dashboard menu item", () => {
  it("is visible only in the configured workspace and opens the latest dashboard on each click", async () => {
    workspace.current = { id: "ws-1", name: "NexAI", slug: "nexai", avatar_url: null };
    openPreview.mockClear();
    fetchQuery.mockReset();
    const { rerender } = render(<AppSidebar />);
    expect(screen.queryByRole("button", { name: "SEO Dashboard" })).not.toBeInTheDocument();

    const dashboard = (id: string) => ({
      id, filename: "SEO_GEO_Dashboard.html", content_type: "text/html; charset=utf-8",
    });
    fetchQuery
      .mockResolvedValueOnce([dashboard("first")])
      .mockResolvedValueOnce([
        dashboard("first"),
        dashboard("latest"),
        { ...dashboard("different-file"), filename: "other.html" },
        { ...dashboard("wrong-type"), content_type: "text/plain" },
      ]);
    workspace.current = { ...workspace.current, id: "4f5aea5a-329e-402f-90a5-152e1fac78ff" };
    rerender(<AppSidebar />);
    const menu = screen.getByRole("button", { name: "SEO Dashboard" });

    fireEvent.click(menu);
    await waitFor(() => expect(openPreview).toHaveBeenLastCalledWith({ kind: "full", attachment: dashboard("first") }));
    fireEvent.click(menu);
    await waitFor(() => expect(openPreview).toHaveBeenLastCalledWith({ kind: "full", attachment: dashboard("latest") }));
    expect(fetchQuery).toHaveBeenCalledTimes(2);
    expect(fetchQuery).toHaveBeenLastCalledWith({
      queryKey: ["attachments", "12b59e10-79a3-4df6-8394-cfa5a909a65d"],
      staleTime: 0,
    });
  });
});
