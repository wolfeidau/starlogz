import { Outlet, useNavigate } from "@tanstack/react-router";
import { Fragment, useEffect, useState } from "react";
import {
  activePreset,
  hasActiveFilters,
  INSIGHT_CATEGORIES,
  type ListSearchParams,
  preserveListSearch,
  toCategoriesArg,
  toKeyedArg,
  toStatusesArg,
} from "../../lib/list_filters";
import { formatSinceLabel } from "../../lib/time";
import { LoadMoreButton } from "../../ui/load_more_button";
import { ProjectRail } from "../../ui/project_rail";
import { ViewTabs } from "../../ui/view_tabs";
import { useDashboardInsightPages } from "./dashboard_pagination";
import { InsightRow } from "./insight_row";
import { newSinceIndex, readLastSeen, writeLastSeen } from "./last_seen";
import { toGroups } from "./log_groups";
import { SearchBox } from "./search_box";
import "./insights.css";

export function InsightsRoute({
  project,
  q,
  tag,
  status,
  category,
  keyed,
}: {
  project: string;
} & ListSearchParams) {
  const navigate = useNavigate();
  const query = q ?? "";
  const selectedTag = tag ?? "";
  const listSearch = preserveListSearch({ q, tag, status, category, keyed });
  const statuses = toStatusesArg(status);
  const categories = toCategoriesArg(category);
  const keyedArg = toKeyedArg(keyed);
  const preset = activePreset({ category, keyed });
  const filtered = hasActiveFilters(listSearch);

  const insightPages = useDashboardInsightPages({
    isAuthenticated: true,
    activeProject: project,
    query,
    selectedTag,
    statuses,
    categories,
    keyed: keyedArg,
  });
  const insights = insightPages.insights;
  const searching = query.trim() !== "";

  // Held for the whole visit so the divider stays put while we record "now"; the router remounts per project.
  const [lastSeen] = useState(() => readLastSeen(project));
  useEffect(() => writeLastSeen(project, new Date()), [project]);
  const sinceIndex = searching ? null : newSinceIndex(insights, lastSeen);

  const setSearch = (next: Partial<ListSearchParams>) =>
    void navigate({
      to: "/dashboard/$project",
      params: { project },
      search: { ...listSearch, ...next },
      replace: true,
    });

  return (
    <div className="project-layout">
      <ProjectRail
        project={project}
        selectedTag={selectedTag}
        onTagChange={(next) => setSearch({ tag: next })}
      />

      <div className="project-main">
        <h1 className="project-title" id="project-title" tabIndex={-1}>
          {project}
        </h1>
        <div className="search-row">
          <SearchBox
            query={query}
            onQueryChange={(value) => setSearch({ q: value || undefined })}
          />
          <ViewTabs project={project} active="list" search={listSearch} />
        </div>

        <div className="filter-bar">
          <fieldset aria-label="View scope" className="preset-group">
            <button
              aria-pressed={preset === "all"}
              className="preset-button"
              onClick={() =>
                setSearch({ category: undefined, keyed: undefined })
              }
              type="button"
            >
              All
            </button>
            <button
              aria-pressed={preset === "index"}
              className="preset-button"
              onClick={() => setSearch({ keyed: "keyed", category: undefined })}
              type="button"
            >
              Index
            </button>
            <button
              aria-pressed={preset === "artifacts"}
              className="preset-button"
              onClick={() =>
                setSearch({ category: "artifacts", keyed: undefined })
              }
              type="button"
            >
              Plans &amp; analyses
            </button>
          </fieldset>

          <div className="filter-controls">
            <select
              aria-label="Filter by status"
              className="filter-select"
              onChange={(event) =>
                setSearch({ status: event.target.value || undefined })
              }
              value={status ?? ""}
            >
              <option value="">Active</option>
              <option value="archived">Archived</option>
              <option value="superseded">Superseded</option>
              <option value="all">All statuses</option>
            </select>

            <select
              aria-label="Filter by category"
              className="filter-select"
              onChange={(event) =>
                setSearch({ category: event.target.value || undefined })
              }
              value={category ?? ""}
            >
              <option value="">All categories</option>
              <option value="artifacts">Plans &amp; analyses</option>
              {INSIGHT_CATEGORIES.map((item) => (
                <option key={item} value={item}>
                  {item}
                </option>
              ))}
            </select>

            {filtered && (
              <button
                className="filter-clear"
                onClick={() =>
                  setSearch({
                    tag: undefined,
                    status: undefined,
                    category: undefined,
                    keyed: undefined,
                  })
                }
                type="button"
              >
                Clear filters
              </button>
            )}
          </div>
        </div>

        <section
          className="log-ledger"
          aria-labelledby="insights-heading"
          data-searching={searching}
        >
          <div className="log-heading">
            <h2 id="insights-heading" tabIndex={-1}>
              {searching ? "Search results" : "Insights"}
            </h2>
            <span>{insights.length} shown</span>
          </div>
          {insightPages.isLoading ? (
            <div className="log-state">Loading insights</div>
          ) : insights.length === 0 ? (
            <div className="log-state">No matching insights.</div>
          ) : (
            <>
              {toGroups(insights, searching, new Date()).map((group) => (
                <div
                  className="log-day"
                  data-mode={searching ? "search" : "list"}
                  key={group.key}
                >
                  {!searching && (
                    <h3 className="log-day-heading">{group.label}</h3>
                  )}
                  <div className="log-entries">
                    {group.items.map(([insight, index]) => (
                      <Fragment key={insight.id}>
                        {index === sinceIndex && lastSeen && (
                          <div className="log-since">
                            <span>{formatSinceLabel(lastSeen)}</span>
                          </div>
                        )}
                        <InsightRow
                          insight={insight}
                          mode={searching ? "search" : "list"}
                          project={project}
                          listSearch={listSearch}
                          onOpenInsight={(key) =>
                            void navigate({
                              to: "/dashboard/$project/insights/$key",
                              params: { project, key },
                              search: listSearch,
                            })
                          }
                        />
                      </Fragment>
                    ))}
                  </div>
                </div>
              ))}
              {insightPages.hasNextPage && (
                <LoadMoreButton
                  loading={insightPages.isFetchingNextPage}
                  onLoadMore={() => void insightPages.fetchNextPage()}
                />
              )}
            </>
          )}
        </section>
      </div>

      <Outlet />
    </div>
  );
}
