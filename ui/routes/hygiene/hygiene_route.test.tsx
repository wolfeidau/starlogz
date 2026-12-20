import { afterEach, describe, expect, test } from "bun:test";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { TransportProvider } from "@connectrpc/connect-query";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen } from "@testing-library/react";
import { UIService } from "../../../api/gen/proto/es/starlogz/v1/ui_pb";
import { createAppRouter } from "../../router";

afterEach(cleanup);

function renderHygiene({
  auditHandler,
}: {
  auditHandler: () => Record<string, unknown>;
}) {
  const transport = createRouterTransport((router) => {
    router.rpc(UIService.method.getSession, () => ({
      login: "u",
      displayName: "User",
      isOperator: false,
      webSessionId: "w",
    }));
    router.rpc(UIService.method.listProjects, () => ({
      projects: [{ id: "alpha", slug: "alpha", name: "alpha" }],
    }));
    router.rpc(UIService.method.listTags, () => ({ tags: [] }));
    router.rpc(UIService.method.getProjectAudit, auditHandler);
  });
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  });
  const router = createAppRouter({
    queryClient,
    history: createMemoryHistory({
      initialEntries: ["/dashboard/alpha/hygiene"],
    }),
  });
  return render(
    <TransportProvider transport={transport}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </TransportProvider>,
  );
}

describe("hygiene route", () => {
  test("renders clean state when project has no findings", async () => {
    renderHygiene({
      auditHandler: () => ({
        summary: {
          activeCount: 12,
          archivedCount: 3,
          supersededCount: 1,
          keyedCount: 14,
          unkeyedCount: 2,
          unresolvedLinksTotal: 0,
          staleInsightsTotal: 0,
          agingActivePlansTotal: 0,
          projectSlugTagTotal: 0,
          singletonTagsTotal: 0,
          oversizedNotesTotal: 0,
          oldKeylessTotal: 0,
        },
      }),
    });

    expect(
      await screen.findByText("No hygiene issues found in this project."),
    ).toBeTruthy();
    expect(screen.getByText("14 / 2")).toBeTruthy();
    expect(screen.getByText("3 / 1")).toBeTruthy();
  });

  test("renders actionable finding sections, truncation notices, and detail links", async () => {
    const ts = timestampFromDate(new Date(2026, 4, 1, 10, 0));
    renderHygiene({
      auditHandler: () => ({
        summary: {
          activeCount: 8,
          archivedCount: 2,
          supersededCount: 1,
          keyedCount: 9,
          unkeyedCount: 2,
          unresolvedLinksTotal: 2,
          staleInsightsTotal: 1,
          agingActivePlansTotal: 1,
          projectSlugTagTotal: 0,
          singletonTagsTotal: 1,
          oversizedNotesTotal: 1,
          oldKeylessTotal: 1,
        },
        unresolvedLinks: [
          {
            source: {
              id: "u-1",
              key: "broken-note",
              title: "Broken Note",
              category: "fact",
              status: "active",
              updatedAt: ts,
            },
            targetKey: "missing-key",
            reason: "missing_target",
          },
        ],
        unresolvedLinksTruncated: true,
        agingActivePlans: [
          {
            insight: {
              id: "p-1",
              key: "old-plan",
              title: "Old Plan",
              category: "plan",
              status: "active",
              updatedAt: ts,
            },
            ageDays: 21,
          },
        ],
        staleInsights: [
          {
            insight: {
              id: "s-1",
              key: "stale-note",
              category: "decision",
              status: "active",
              updatedAt: ts,
              verifiedAt: ts,
            },
            ageDays: 120,
          },
        ],
        oversizedNotes: [
          {
            insight: {
              id: "o-1",
              key: "long-note",
              category: "context",
              status: "active",
              updatedAt: ts,
            },
            charLength: 2400,
          },
        ],
        singletonTags: [
          {
            tag: "one-off",
            insight: {
              id: "t-1",
              key: "tagged-note",
              category: "fact",
              status: "active",
              updatedAt: ts,
            },
          },
        ],
        oldKeylessInsights: [
          {
            insight: {
              id: "019fabcd-9999-7000-8000-000000000000",
              key: "",
              category: "general",
              status: "active",
              updatedAt: ts,
            },
            ageDays: 45,
          },
        ],
      }),
    });

    expect(
      await screen.findByRole("heading", {
        name: "Unresolved links and supersessions",
      }),
    ).toBeTruthy();
    expect(screen.getByText("Missing target")).toBeTruthy();
    expect(screen.getByText("Showing the first 1 of 2.")).toBeTruthy();
    expect(
      screen.getByRole("link", { name: "Broken Note" }).getAttribute("href"),
    ).toBe("/dashboard/alpha/insights/broken-note");
    expect(screen.getByText("21d old")).toBeTruthy();
    expect(screen.getByText("120d unverified")).toBeTruthy();
    expect(screen.getByText("2400 chars")).toBeTruthy();
    expect(screen.getByText("one-off")).toBeTruthy();
    expect(
      screen.getByRole("link", { name: "019fabcd" }).getAttribute("href"),
    ).toBe(
      "/dashboard/alpha/insights/by-id/019fabcd-9999-7000-8000-000000000000",
    );
    expect(
      screen.getByText("No findings for: project-slug tags."),
    ).toBeTruthy();
  });

  test("renders error state when audit request fails", async () => {
    renderHygiene({
      auditHandler: () => {
        throw new ConnectError("boom", Code.Internal);
      },
    });
    expect(
      await screen.findByText("Unable to load hygiene report."),
    ).toBeTruthy();
  });
});
