import { useQuery } from "@connectrpc/connect-query";
import { Link, useNavigate } from "@tanstack/react-router";
import type { ReactNode } from "react";
import type { AuditInsightRef } from "../../../api/gen/proto/es/starlogz/v1/ui_pb";
import { getProjectAudit } from "../../../api/gen/proto/es/starlogz/v1/ui-UIService_connectquery";
import { Metric } from "../../components/metric";
import { Pill } from "../../components/pill";
import { StatusBadge } from "../../components/status_badge";
import { Tag } from "../../components/tag";
import { formatTimestamp } from "../../lib/time";
import { ProjectRail } from "../insights/project_rail";
import { ViewTabs } from "../insights/view_tabs";
import "./hygiene.css";

function reasonLabel(reason: string): string {
  const labels: Record<string, string> = {
    missing_target: "Missing target",
    missing_superseding_key: "Missing superseding key",
    inactive_superseding_key: "Inactive superseding key",
  };
  return labels[reason] ?? reason;
}

function AuditRefLink({
  project,
  reference,
}: {
  project: string;
  reference?: AuditInsightRef;
}) {
  if (!reference) return null;
  const label = reference.title || reference.key || reference.id.slice(0, 8);
  const showKey = Boolean(reference.title && reference.key);
  return (
    <>
      {reference.key ? (
        <Link
          className={reference.title ? "hygiene-link" : "hygiene-link mono"}
          params={{ project, key: reference.key }}
          to="/dashboard/$project/insights/$key"
        >
          {label}
        </Link>
      ) : (
        <Link
          className={reference.title ? "hygiene-link" : "hygiene-link mono"}
          params={{ project, id: reference.id }}
          to="/dashboard/$project/insights/by-id/$id"
        >
          {label}
        </Link>
      )}
      {showKey && <span className="insight-row-key mono">{reference.key}</span>}
      {reference.category && <Pill>{reference.category}</Pill>}
      <StatusBadge status={reference.status} />
    </>
  );
}

function HygieneSection({
  title,
  total,
  shown,
  truncated,
  children,
}: {
  title: string;
  total: number;
  shown: number;
  truncated: boolean;
  children: ReactNode;
}) {
  return (
    <section className="panel">
      <div className="panel-heading">
        <h2>{title}</h2>
        <span>{total}</span>
      </div>
      <ul className="hygiene-list">{children}</ul>
      {truncated && (
        <p className="hygiene-truncated">
          Showing the first {shown} of {total}.
        </p>
      )}
    </section>
  );
}

export function HygieneRoute({ project }: { project: string }) {
  const navigate = useNavigate();
  const audit = useQuery(getProjectAudit, { project });
  const data = audit.data;
  const summary = data?.summary;

  const totalFindings = summary
    ? summary.unresolvedLinksTotal +
      summary.staleInsightsTotal +
      summary.agingActivePlansTotal +
      summary.projectSlugTagTotal +
      summary.singletonTagsTotal +
      summary.oversizedNotesTotal +
      summary.oldKeylessTotal
    : 0;

  const cleanChecks: string[] = [];
  if (summary) {
    if (summary.unresolvedLinksTotal === 0)
      cleanChecks.push("unresolved links");
    if (summary.agingActivePlansTotal === 0)
      cleanChecks.push("aging active plans");
    if (summary.staleInsightsTotal === 0) cleanChecks.push("stale insights");
    if (summary.oversizedNotesTotal === 0) cleanChecks.push("oversized notes");
    if (summary.projectSlugTagTotal === 0)
      cleanChecks.push("project-slug tags");
    if (summary.singletonTagsTotal === 0) cleanChecks.push("singleton tags");
    if (summary.oldKeylessTotal === 0) cleanChecks.push("old keyless entries");
  }

  return (
    <div className="project-layout">
      <ProjectRail
        project={project}
        selectedTag=""
        onTagChange={(tag) =>
          void navigate({
            to: "/dashboard/$project",
            params: { project },
            search: { tag },
          })
        }
      />

      <div className="project-main">
        <h1 className="project-title" id="project-title" tabIndex={-1}>
          {project}
        </h1>
        <ViewTabs project={project} active="hygiene" />

        {audit.isLoading ? (
          <div className="empty-panel">Loading hygiene report</div>
        ) : audit.error || !data || !summary ? (
          <div className="empty-panel">Unable to load hygiene report.</div>
        ) : (
          <>
            <section aria-label="Hygiene summary" className="summary-grid">
              <Metric label="Findings" value={totalFindings} />
              <Metric label="Active" value={summary.activeCount} />
              <Metric
                label="Keyed / unkeyed"
                value={`${summary.keyedCount} / ${summary.unkeyedCount}`}
              />
              <Metric
                label="Archived / superseded"
                value={`${summary.archivedCount} / ${summary.supersededCount}`}
              />
            </section>

            {totalFindings === 0 ? (
              <div className="empty-panel">
                No hygiene issues found in this project.
              </div>
            ) : (
              <div className="hygiene-sections">
                {summary.unresolvedLinksTotal > 0 && (
                  <HygieneSection
                    shown={data.unresolvedLinks.length}
                    title="Unresolved links and supersessions"
                    total={summary.unresolvedLinksTotal}
                    truncated={data.unresolvedLinksTruncated}
                  >
                    {data.unresolvedLinks.map((item) => (
                      <li
                        className="hygiene-item"
                        key={`${item.source?.id ?? ""}:${item.targetKey}:${item.reason}`}
                      >
                        <div className="hygiene-item-main">
                          <AuditRefLink
                            project={project}
                            reference={item.source}
                          />
                        </div>
                        <div className="hygiene-item-meta">
                          <span className="mono">{item.targetKey}</span>
                          <span className="hygiene-reason">
                            {reasonLabel(item.reason)}
                          </span>
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {summary.agingActivePlansTotal > 0 && (
                  <HygieneSection
                    shown={data.agingActivePlans.length}
                    title="Aging active plans"
                    total={summary.agingActivePlansTotal}
                    truncated={data.agingActivePlansTruncated}
                  >
                    {data.agingActivePlans.map((item) => (
                      <li
                        className="hygiene-item"
                        key={item.insight?.id ?? item.ageDays}
                      >
                        <div className="hygiene-item-main">
                          <AuditRefLink
                            project={project}
                            reference={item.insight}
                          />
                        </div>
                        <div className="hygiene-item-meta">
                          <span>{item.ageDays}d old</span>
                          <span>
                            Updated {formatTimestamp(item.insight?.updatedAt)}
                          </span>
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {summary.staleInsightsTotal > 0 && (
                  <HygieneSection
                    shown={data.staleInsights.length}
                    title="Stale insights"
                    total={summary.staleInsightsTotal}
                    truncated={data.staleInsightsTruncated}
                  >
                    {data.staleInsights.map((item) => (
                      <li
                        className="hygiene-item"
                        key={item.insight?.id ?? item.ageDays}
                      >
                        <div className="hygiene-item-main">
                          <AuditRefLink
                            project={project}
                            reference={item.insight}
                          />
                        </div>
                        <div className="hygiene-item-meta">
                          <span>{item.ageDays}d unverified</span>
                          <span>
                            Verified {formatTimestamp(item.insight?.verifiedAt)}
                          </span>
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {summary.oversizedNotesTotal > 0 && (
                  <HygieneSection
                    shown={data.oversizedNotes.length}
                    title="Oversized notes"
                    total={summary.oversizedNotesTotal}
                    truncated={data.oversizedNotesTruncated}
                  >
                    {data.oversizedNotes.map((item) => (
                      <li
                        className="hygiene-item"
                        key={item.insight?.id ?? item.charLength}
                      >
                        <div className="hygiene-item-main">
                          <AuditRefLink
                            project={project}
                            reference={item.insight}
                          />
                        </div>
                        <div className="hygiene-item-meta">
                          <span>{item.charLength} chars</span>
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {summary.projectSlugTagTotal > 0 && (
                  <HygieneSection
                    shown={data.projectSlugTagInsights.length}
                    title="Project-slug tags"
                    total={summary.projectSlugTagTotal}
                    truncated={data.projectSlugTagTruncated}
                  >
                    {data.projectSlugTagInsights.map((ref) => (
                      <li className="hygiene-item" key={ref.id}>
                        <div className="hygiene-item-main">
                          <AuditRefLink project={project} reference={ref} />
                        </div>
                        <div className="hygiene-item-meta">
                          <span>Updated {formatTimestamp(ref.updatedAt)}</span>
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {summary.singletonTagsTotal > 0 && (
                  <HygieneSection
                    shown={data.singletonTags.length}
                    title="Singleton tags"
                    total={summary.singletonTagsTotal}
                    truncated={data.singletonTagsTruncated}
                  >
                    {data.singletonTags.map((item) => (
                      <li
                        className="hygiene-item"
                        key={`${item.tag}:${item.insight?.id ?? ""}`}
                      >
                        <div className="hygiene-item-main">
                          <Tag>{item.tag}</Tag>
                          <AuditRefLink
                            project={project}
                            reference={item.insight}
                          />
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {summary.oldKeylessTotal > 0 && (
                  <HygieneSection
                    shown={data.oldKeylessInsights.length}
                    title="Old keyless entries"
                    total={summary.oldKeylessTotal}
                    truncated={data.oldKeylessTruncated}
                  >
                    {data.oldKeylessInsights.map((item) => (
                      <li
                        className="hygiene-item"
                        key={item.insight?.id ?? item.ageDays}
                      >
                        <div className="hygiene-item-main">
                          <AuditRefLink
                            project={project}
                            reference={item.insight}
                          />
                        </div>
                        <div className="hygiene-item-meta">
                          <span>{item.ageDays}d old</span>
                          <span>
                            Updated {formatTimestamp(item.insight?.updatedAt)}
                          </span>
                        </div>
                      </li>
                    ))}
                  </HygieneSection>
                )}

                {cleanChecks.length > 0 && (
                  <p className="hygiene-clean-checks">
                    No findings for: {cleanChecks.join(", ")}.
                  </p>
                )}
              </div>
            )}
          </>
        )}
      </div>
    </div>
  );
}
