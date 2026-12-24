import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import { issueKeys } from "@multica/core/issues/queries";
import type { AgentTask } from "@multica/core/types";
import enIssues from "../../locales/en/issues.json";
import enCommon from "../../locales/en/common.json";
import { ExecutionLogSection } from "./execution-log-section";

vi.mock("@multica/core/api", () => ({ api: { listTasksByIssue: vi.fn() } }));
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => null }));
vi.mock("../../common/task-transcript", () => ({ TranscriptButton: () => null }));
vi.mock("../../agents/components/agent-activity-hover-content", () => ({ formatDuration: () => "0s" }));
vi.mock("./terminate-task-confirm-dialog", () => ({ TerminateTaskConfirmDialog: () => null }));
vi.mock("@multica/ui/components/ui/tooltip", () => ({
  Tooltip: () => null,
  TooltipTrigger: () => null,
  TooltipContent: () => null,
}));

describe("execution log realtime consumer", () => {
  it("moves a refreshed failed task out of active work and exposes its failure in history", async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const key = issueKeys.tasks("issue-1");
    const task: AgentTask = {
      id: "task-1", agent_id: "agent-1", runtime_id: "runtime-1",
      issue_id: "issue-1", status: "running", priority: 0,
      created_at: "2026-12-08T00:00:00Z", dispatched_at: null,
      started_at: null, completed_at: null, result: null, error: null,
      trigger_summary: "Synthetic run",
    };
    qc.setQueryData(key, [task]);
    const { unmount } = render(
      <QueryClientProvider client={qc}>
        <I18nProvider locale="en" resources={{ en: { issues: enIssues, common: enCommon } }}>
          <ExecutionLogSection issueId="issue-1" />
        </I18nProvider>
      </QueryClientProvider>,
    );
    try {
      expect(screen.getByTitle("Working")).toBeVisible();
      act(() => qc.setQueryData(key, [{ ...task, status: "failed", failure_reason: "timeout" }]));
      fireEvent.click(await screen.findByRole("button", { name: "Show past runs (1)" }));
      expect(screen.queryByTitle("Working")).not.toBeInTheDocument();
      expect(screen.getByTitle("Task timed out")).toBeVisible();
      expect(screen.getAllByText("Synthetic run")).toHaveLength(1);
    } finally {
      unmount();
      qc.clear();
    }
  });
});
