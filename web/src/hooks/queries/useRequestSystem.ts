import { queryOptions, useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useMemo } from "react";
import {
  getRequestSystemStatus,
  listRequestSystemRecords,
  type RequestSystemRecord,
  type RequestSystemView,
  type RequestTitleRef,
} from "@/api/requestSystem";
import { pluginTitleState, type PluginTitleState } from "@/lib/requestSystem";
import { loadRequestSystemTitle } from "@/lib/requestTitleLoader";
import { requestKeys } from "./keys";
import { REQUEST_DOWNLOAD_REFETCH_INTERVAL, REQUESTS_STALE_TIME } from "./requestTiming";

// Reads for requests run by a plugin. While the built-in system runs, only the
// status is read, and none of the other queries here start.

/** How often a count or a queue that stays on screen is read again. */
const APPROVER_POLL_INTERVAL = 60_000;

/** Rows per page of a request list. */
const RECORDS_PAGE_SIZE = 25;

const statusQuery = queryOptions({
  queryKey: requestKeys.systemStatus(),
  queryFn: ({ signal }) => getRequestSystemStatus(signal),
  staleTime: REQUESTS_STALE_TIME,
});

function titleQuery(ref: RequestTitleRef) {
  return queryOptions({
    queryKey: requestKeys.systemTitle(ref.media_type, ref.tmdb_id),
    queryFn: () => loadRequestSystemTitle(ref),
    staleTime: REQUESTS_STALE_TIME,
  });
}

/** Whether a plugin runs requests, and what the viewer may do with it. */
export function useRequestSystemStatus(
  options: {
    enabled?: boolean;
    refetchOnMount?: boolean;
    /** Reads it again every minute for someone who approves, for a count that stays on screen. */
    poll?: boolean;
  } = {},
) {
  return useQuery({
    ...statusQuery,
    enabled: options.enabled ?? true,
    refetchInterval: (query) =>
      options.poll && query.state.data?.approves.length ? APPROVER_POLL_INTERVAL : false,
    ...(options.refetchOnMount !== undefined && { refetchOnMount: options.refetchOnMount }),
  });
}

/**
 * Whether a plugin runs requests, for a click that can come before the status
 * has loaded. An unreadable status counts as no: the older operation then
 * reports what is wrong, and never sends a request the plugin did not check.
 */
export function useResolveRequestSystem(): () => Promise<boolean> {
  const queryClient = useQueryClient();
  return useCallback(
    () =>
      queryClient.ensureQueryData(statusQuery).then(
        (status) => status.active,
        () => false,
      ),
    [queryClient],
  );
}

export interface PluginTitleInput {
  media_type: string;
  tmdb_id: number;
  availability?: string;
}

/** The title as the plugin operations take it, or undefined for one they refuse. */
function titleRef(title: PluginTitleInput | undefined): RequestTitleRef | undefined {
  if (!title || !Number.isInteger(title.tmdb_id) || title.tmdb_id <= 0) return undefined;
  if (title.media_type !== "movie" && title.media_type !== "series") return undefined;
  return { media_type: title.media_type, tmdb_id: title.tmdb_id };
}

/**
 * What a title's card or page shows while a plugin runs requests; undefined
 * while the built-in system does, and until the answer is there. Cards ask one
 * by one and share calls (loadRequestSystemTitle). With `poll` the title is
 * read again while something on it is being worked on.
 */
export function usePluginTitle(
  title: PluginTitleInput | undefined,
  options: { enabled?: boolean; refetchStatus?: boolean; poll?: boolean } = {},
): PluginTitleState | undefined {
  const enabled = options.enabled ?? true;
  const status = useRequestSystemStatus({ enabled, refetchOnMount: options.refetchStatus });
  const ref = titleRef(title);
  const active = enabled && status.data?.active === true && ref !== undefined;
  const { data } = useQuery({
    ...titleQuery(ref ?? { media_type: "movie", tmdb_id: 0 }),
    enabled: active,
    refetchInterval: (query) =>
      options.poll && query.state.data?.records.some((record) => record.phase === "working")
        ? REQUEST_DOWNLOAD_REFETCH_INTERVAL
        : false,
  });
  const inLibrary = title?.availability === "available";
  return useMemo(
    () => (active && data ? pluginTitleState(data, inLibrary) : undefined),
    [active, data, inLibrary],
  );
}

/** One view of the plugin's requests, a page at a time, newest first. */
export function useRequestSystemRecords(
  view: RequestSystemView,
  options: { enabled?: boolean } = {},
) {
  const query = useInfiniteQuery({
    queryKey: requestKeys.systemRecords(view),
    queryFn: ({ pageParam, signal }) =>
      listRequestSystemRecords(view, { cursor: pageParam, limit: RECORDS_PAGE_SIZE, signal }),
    initialPageParam: undefined as string | undefined,
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: (last, _pages, _lastParam, params) =>
      last.nextCursor && !params.includes(last.nextCursor) ? last.nextCursor : undefined,
    enabled: options.enabled ?? true,
    staleTime: REQUESTS_STALE_TIME,
    refetchInterval: (state) => {
      const working = state.state.data?.pages.some((page) =>
        page.items.some((one) => one.phase === "working"),
      );
      if (working) return REQUEST_DOWNLOAD_REFETCH_INTERVAL;
      // Others add to the queue and decide on it while it is on screen.
      return view === "queue" ? APPROVER_POLL_INTERVAL : false;
    },
  });
  const pages = query.data?.pages;
  // A request made while the pages load moves the rest down, onto two pages.
  const records = useMemo(() => {
    const seen = new Set<string | undefined>();
    return (pages ?? [])
      .flatMap((page): RequestSystemRecord[] => page.items)
      .filter((record) => !seen.has(record.id) && Boolean(seen.add(record.id)));
  }, [pages]);
  return { ...query, records };
}
