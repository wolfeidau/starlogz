import { afterEach, describe, expect, test } from "bun:test";
import { create } from "@bufbuild/protobuf";
import { cleanup, render } from "@testing-library/react";
import { GetProjectDashboardResponseSchema } from "../../gen/starlogz/v1/ui_pb";
import { SummaryTiles } from "./summary";

afterEach(cleanup);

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
