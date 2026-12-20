import { afterEach, describe, expect, test } from "bun:test";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import {
  GetProjectDashboardResponseSchema,
  InsightSchema,
} from "../../../api/gen/proto/es/starlogz/v1/ui_pb";
import { SummaryTiles } from "../overview/summary";
import { InsightRow } from "./insight_row";

afterEach(cleanup);

async function renderInRouter(ui: ReactNode) {
  const router = createRouter({
    routeTree: createRootRoute({ component: () => ui }),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  await router.load();
  return render(<RouterProvider router={router as never} />);
}

describe("InsightRow", () => {
  test("renders title alongside key, status badge, superseded_by, and search snippet marks", async () => {
    const insight = create(InsightSchema, {
      id: "id-1",
      key: "lambda-deploy-plan",
      title: "Lambda deployment plan",
      category: "plan",
      source: "agent",
      status: "superseded",
      supersededBy: "native-lambda-runtime",
      tags: ["deploy"],
      updatedAt: timestampFromDate(new Date(2026, 5, 7, 12, 0)),
      renderedHtml: "<p>Full body</p>",
      snippetHtml: "Deploy uses <mark>Lambda</mark> native runtime",
    });

    await renderInRouter(
      <InsightRow
        insight={insight}
        listSearch={{ q: "lambda" }}
        mode="search"
        onOpenInsight={() => {}}
        project="alpha"
      />,
    );

    expect(
      await screen.findByRole("link", { name: "Lambda deployment plan" }),
    ).toBeTruthy();
    expect(screen.getByText("lambda-deploy-plan")).toBeTruthy();
    expect(screen.getByText("superseded")).toBeTruthy();
    expect(screen.getByText("native-lambda-runtime")).toBeTruthy();
    const mark = document.querySelector(".insight-row-snippet mark");
    expect(mark?.textContent).toBe("Lambda");
    expect(screen.queryByText("Full body")).toBeNull();
  });
});

describe("SummaryTiles", () => {
  test("renders archived and superseded lifecycle counts when nonzero", () => {
    const dashboard = create(GetProjectDashboardResponseSchema, {
      totalInsights: 5,
      archivedCount: 2,
      supersededCount: 1,
    });
    render(<SummaryTiles dashboard={dashboard} />);
    const lead = document.querySelector("p.overview-lead");
    expect(lead?.textContent).toBe(
      "5 active insights · 2 archived · 1 superseded",
    );
  });
});
