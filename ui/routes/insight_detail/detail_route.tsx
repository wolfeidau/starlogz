import { useQuery } from "@connectrpc/connect-query";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { getInsight } from "../../../api/gen/proto/es/starlogz/v1/ui-UIService_connectquery";
import type { InsightSelector } from "../../lib/insight_navigation";
import { preserveListSearch } from "../insights/list_filters";
import { InsightDetail } from "./insight_detail";

export function InsightDetailRoute({
  project,
  selector,
}: {
  project: string;
  selector: InsightSelector;
}) {
  const navigate = useNavigate();
  const listSearch = preserveListSearch(useSearch({ strict: false }));
  const detail = useQuery(getInsight, {
    project,
    selector,
    relationLimit: 50,
  });

  return (
    <InsightDetail
      project={project}
      selector={selector}
      detail={detail.data}
      error={detail.error}
      loading={detail.isLoading}
      onClose={() =>
        void navigate({
          to: "/dashboard/$project",
          params: { project },
          search: listSearch,
        })
      }
      onNavigate={(next) =>
        void (next.case === "key"
          ? navigate({
              to: "/dashboard/$project/insights/$key",
              params: { project, key: next.value },
              search: listSearch,
            })
          : navigate({
              to: "/dashboard/$project/insights/by-id/$id",
              params: { project, id: next.value },
              search: listSearch,
            }))
      }
    />
  );
}
