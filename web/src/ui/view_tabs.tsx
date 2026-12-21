import { Link } from "@tanstack/react-router";
import type { ListSearchParams } from "../lib/list_filters";
import "./project_chrome.css";

export function ViewTabs({
  project,
  active,
  search,
}: {
  project: string;
  active: "list" | "hygiene" | "overview";
  search?: ListSearchParams;
}) {
  return (
    <nav aria-label="Project views" className="view-tabs">
      <Link
        activeOptions={{ exact: true }}
        aria-current={active === "list" ? "page" : undefined}
        className="view-tab"
        data-active={active === "list"}
        params={{ project }}
        search={search ?? {}}
        to="/dashboard/$project"
      >
        List
      </Link>
      <Link
        activeOptions={{ exact: true }}
        aria-current={active === "hygiene" ? "page" : undefined}
        className="view-tab"
        data-active={active === "hygiene"}
        params={{ project }}
        to="/dashboard/$project/hygiene"
      >
        Hygiene
      </Link>
      <Link
        activeOptions={{ exact: true }}
        aria-current={active === "overview" ? "page" : undefined}
        className="view-tab"
        data-active={active === "overview"}
        params={{ project }}
        to="/dashboard/$project/overview"
      >
        Overview
      </Link>
    </nav>
  );
}
