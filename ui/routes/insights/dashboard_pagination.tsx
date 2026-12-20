import { useInfiniteQuery } from "@connectrpc/connect-query";
import {
  listInsights,
  searchInsights,
} from "../../../api/gen/proto/es/starlogz/v1/ui-UIService_connectquery";

export function nextPageCursor(page: { nextCursor: string }) {
  return page.nextCursor || undefined;
}

export function useDashboardInsightPages({
  isAuthenticated,
  activeProject,
  query,
  selectedTag,
  statuses = [],
  categories = [],
  keyed = "",
}: {
  isAuthenticated: boolean;
  activeProject: string;
  query: string;
  selectedTag: string;
  statuses?: string[];
  categories?: string[];
  keyed?: string;
}) {
  const searching = query.trim() !== "";
  const search = useInfiniteQuery(
    searchInsights,
    {
      project: activeProject,
      query,
      tags: selectedTag ? [selectedTag] : [],
      statuses,
      categories,
      keyed,
      limit: 100,
      cursor: "",
    },
    {
      enabled: isAuthenticated && activeProject !== "" && searching,
      pageParamKey: "cursor",
      getNextPageParam: nextPageCursor,
    },
  );
  const listed = useInfiniteQuery(
    listInsights,
    {
      project: activeProject,
      tag: selectedTag,
      statuses,
      categories,
      keyed,
      limit: 100,
      cursor: "",
    },
    {
      enabled: isAuthenticated && activeProject !== "" && !searching,
      pageParamKey: "cursor",
      getNextPageParam: nextPageCursor,
    },
  );
  const active = searching ? search : listed;

  return {
    insights: active.data?.pages.flatMap((page) => page.insights) ?? [],
    isLoading: listed.isLoading || search.isLoading,
    hasNextPage: active.hasNextPage,
    isFetchingNextPage: active.isFetchingNextPage,
    fetchNextPage: active.fetchNextPage,
  };
}
