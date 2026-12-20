import { Link } from "@tanstack/react-router";
import type { Insight } from "../../../api/gen/proto/es/starlogz/v1/ui_pb";
import { Pill } from "../../components/pill";
import { StatusBadge } from "../../components/status_badge";
import { Tag } from "../../components/tag";
import { RenderedMarkdown } from "../../lib/markdown";
import { formatTime, formatTimestamp } from "../../lib/time";
import type { ListSearchParams } from "./list_filters";
import "./insights.css";

function StarMark() {
  return (
    <svg
      aria-hidden="true"
      className="insight-row-star"
      focusable="false"
      viewBox="0 0 16 16"
    >
      <path
        d="M8 0.5 L9.6 6.4 L15.5 8 L9.6 9.6 L8 15.5 L6.4 9.6 L0.5 8 L6.4 6.4 Z"
        fill="currentColor"
      />
    </svg>
  );
}

export function InsightRow({
  insight,
  project,
  listSearch,
  mode,
  onOpenInsight,
}: {
  insight: Insight;
  project: string;
  listSearch: ListSearchParams;
  mode: "list" | "search";
  onOpenInsight: (key: string) => void;
}) {
  const Heading = mode === "list" ? "h4" : "h3";
  const hasTitle = Boolean(insight.title);
  const label = insight.title || insight.key || insight.id.slice(0, 8);
  const showSnippet = mode === "search" && Boolean(insight.snippetHtml);

  return (
    <article
      className="insight-row"
      data-category={insight.category || "general"}
      data-insight-id={insight.id}
      data-status={insight.status || "active"}
    >
      {mode === "list" && <StarMark />}
      <div className="insight-row-head">
        <Heading className={hasTitle ? "insight-row-title" : "mono"}>
          {insight.key ? (
            <Link
              className="insight-row-link"
              params={{ project, key: insight.key }}
              search={listSearch}
              to="/dashboard/$project/insights/$key"
            >
              {label}
            </Link>
          ) : (
            <Link
              className="insight-row-link"
              params={{ project, id: insight.id }}
              search={listSearch}
              to="/dashboard/$project/insights/by-id/$id"
            >
              {label}
            </Link>
          )}
        </Heading>
        {hasTitle && insight.key && (
          <span className="insight-row-key mono">{insight.key}</span>
        )}
        <Pill>{insight.category}</Pill>
        <StatusBadge status={insight.status} />
        <span className="insight-row-updated">
          {mode === "list"
            ? formatTime(insight.updatedAt)
            : formatTimestamp(insight.updatedAt)}
        </span>
      </div>
      <div className="insight-row-content">
        {showSnippet ? (
          <p
            className="insight-row-snippet"
            // biome-ignore lint/security/noDangerouslySetInnerHtml: the server returns bluemonday-sanitized <mark>-only HTML.
            dangerouslySetInnerHTML={{ __html: insight.snippetHtml }}
          />
        ) : (
          <RenderedMarkdown
            html={insight.renderedHtml}
            onOpenInsight={onOpenInsight}
          />
        )}
      </div>
      <div className="insight-row-meta">
        <span>{insight.source}</span>
        {insight.status === "superseded" && insight.supersededBy && (
          <span className="insight-row-superseded">
            Superseded by <span className="mono">{insight.supersededBy}</span>
          </span>
        )}
        {insight.tags.length > 0 && (
          <div className="tag-list">
            {insight.tags.map((name) => (
              <Tag key={name}>{name}</Tag>
            ))}
          </div>
        )}
      </div>
    </article>
  );
}
