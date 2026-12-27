import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { createChatStore, registerChatStore } from "@multica/core/chat";
import { I18nProvider } from "@multica/core/i18n/react";
import { expect, it, vi } from "vitest";
import enChat from "../../locales/en/chat.json";
import { ChatWindow } from "./chat-window";

const pagination = vi.hoisted(() => ({
  fetchNextPage: vi.fn(),
  isFetchingNextPage: false,
}));

vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...await importOriginal<typeof import("@tanstack/react-query")>(),
  useInfiniteQuery: () => ({
    ...pagination,
    hasNextPage: true,
    data: { pages: [{ messages: [{ id: "message-1", role: "user", content: "Hello" }] }] },
  }),
}));

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/auth", async (importOriginal) => ({
  ...await importOriginal<typeof import("@multica/core/auth")>(),
  useAuthStore: () => null,
}));
vi.mock("@multica/core/agents", async (importOriginal) => ({
  ...await importOriginal<typeof import("@multica/core/agents")>(),
  useAgentPresenceDetail: () => "loading",
  useWorkspaceAgentAvailability: () => "loading",
}));
vi.mock("./chat-input", () => ({ ChatInput: () => null }));
vi.mock("./use-chat-context-items", () => ({ useChatContextItems: () => [] }));
vi.mock("./chat-message-list", () => ({
  ChatMessageList: ({ onLoadOlderMessages }: { onLoadOlderMessages: () => void }) =>
    <button onClick={onLoadOlderMessages}>Load older messages</button>,
}));

it("ignores a load-older callback while a previous page is being fetched", () => {
  const chatStore = createChatStore({ storage: localStorage });
  chatStore.setState({ activeSessionId: "session-1" });
  registerChatStore(chatStore);
  const queryClient = new QueryClient({ defaultOptions: { queries: { enabled: false } } });
  const window = () => (
    <QueryClientProvider client={queryClient}>
      <I18nProvider locale="en" resources={{ en: { chat: enChat } }}>
        <ChatWindow />
      </I18nProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(window());

  fireEvent.click(screen.getByRole("button", { name: "Load older messages" }));
  expect(pagination.fetchNextPage).toHaveBeenCalledOnce();

  pagination.isFetchingNextPage = true;
  rerender(window());
  fireEvent.click(screen.getByRole("button", { name: "Load older messages" }));
  expect(pagination.fetchNextPage).toHaveBeenCalledOnce();
});
