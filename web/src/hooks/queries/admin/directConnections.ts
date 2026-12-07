import { useState } from "react";
import {
  onlineManager,
  replaceEqualDeep,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type InfiniteData,
  type QueryClient,
} from "@tanstack/react-query";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";
import { usePageActivity } from "@/hooks/usePageActivity";
import { t } from "@/i18n";

export type DirectConnectionsHostStatus = components["schemas"]["DirectConnectionsHostStatus"];
type DirectConnectionsStatus = components["schemas"]["DirectConnectionsStatus"];
export type DirectConnectionPeer = components["schemas"]["DirectConnectionPeer"];

const STATUS_POLL_INTERVAL = 15_000;

function statusKey(context: ProfileRequestContextSnapshot | null) {
  return [
    "admin",
    "directConnections",
    "status",
    context?.serverOrigin,
    context?.authContextVersion,
    context?.profileId,
    context?.profileTokenGeneration,
  ] as const;
}

/**
 * Counts, per client and query key, the refresh results published to the cache. Each poll
 * result is marked with the count at its start; the cache compares that mark with the
 * count when the result is written, so a refresh published in between makes the poll
 * answer older than the cache. Request order decides, so no server clock is compared and
 * clock skew between replicas cannot hold an old result.
 */
const refreshPublications = new WeakMap<QueryClient, Map<string, number>>();

function publicationCount(client: QueryClient, queryKey: readonly unknown[]) {
  return refreshPublications.get(client)?.get(JSON.stringify(queryKey)) ?? 0;
}

/** Maps each poll result to the publication count at the start of its request. */
const pollStarts = new WeakMap<object, number>();

function recordPublication(client: QueryClient, queryKey: readonly unknown[]) {
  const counts = refreshPublications.get(client) ?? new Map<string, number>();
  counts.set(JSON.stringify(queryKey), publicationCount(client, queryKey) + 1);
  refreshPublications.set(client, counts);
}

/** The rows of a peers page, and again for each Load more. */
export const PEERS_PAGE_SIZE = 50;

type DirectConnectionPeerPage = components["schemas"]["DirectConnectionPeerCollection"];

/** The query key of a peers list: the live list has an empty search. */
function peersKey(context: ProfileRequestContextSnapshot | null, search = "") {
  return [
    "admin",
    "directConnections",
    "peers",
    context?.serverOrigin,
    context?.authContextVersion,
    context?.profileId,
    context?.profileTokenGeneration,
    search,
  ] as const;
}

/** Reads one page of the peers list, for the authority that asked. */
async function readPeersPage(
  profileContext: ProfileRequestContextSnapshot | null,
  { search = "", cursor }: { search?: string; cursor?: string },
  signal?: AbortSignal,
) {
  if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
    throw new StaleApiRequestContextError();
  const result = await v2("GET /api/v2/admin/direct-connections/peers", {
    query: { limit: PEERS_PAGE_SIZE, q: search || undefined, cursor },
    profileContext,
    signal,
  });
  if (!isCapturedProfileAuthorityActive(profileContext)) throw new StaleApiRequestContextError();
  return result;
}

/**
 * The paging of a peers list. A replica that does not run the engine answers any read with no rows
 * and `engine_running: false`, which says nothing about the devices. A read that ends on such a
 * page keeps the pages already shown, cursor included: a poll keeps the rows and their depth, and
 * Load more stays to ask again.
 */
const peerPaging = {
  initialPageParam: undefined as string | undefined,
  getNextPageParam: (last: DirectConnectionPeerPage) => last.page.next_cursor || undefined,
  structuralSharing: (cached: unknown, incoming: unknown) => {
    const last = (incoming as InfiniteData<DirectConnectionPeerPage>).pages.at(-1);
    if (cached !== undefined && last?.items.length === 0 && !last.engine_running) return cached;
    return replaceEqualDeep(cached, incoming);
  },
};

/**
 * The devices with a direct path to the API host now, while the page is visible. Load more adds a
 * page, and each poll reads every loaded page again in order, each from the cursor the page before
 * it just returned, so a device that connected or left anywhere in the list shows on the next
 * poll. The first page's total is the count of all devices.
 */
export function useAdminDirectConnectionPeers() {
  const pageActivity = usePageActivity();
  const profileContext = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: peersKey(profileContext),
    enabled: profileContext !== null,
    queryFn: ({ pageParam, signal }) =>
      readPeersPage(profileContext, { cursor: pageParam }, signal),
    ...peerPaging,
    staleTime: STATUS_POLL_INTERVAL,
    refetchInterval: pageActivity.canApplyRealtimeUpdates ? STATUS_POLL_INTERVAL : false,
  });
}

/**
 * A search's first page came from a replica that does not run the engine. That replica has no
 * devices, which says nothing about the matches, so the search asks again and, after its retries,
 * shows this error rather than "No device matches". Its answer reads no names, so a retry is free.
 */
class SearchWithoutEngineError extends Error {
  constructor() {
    super(t("web.common.ui.loadError.generic"));
    this.name = "SearchWithoutEngineError";
  }
}

/**
 * The pages of a search. Only the search text and Load more read them: no interval, reconnect,
 * window focus or remount refetch, and a term that was left is dropped from the cache, so typing it
 * again reads a fresh first page. A failed read is not retried, and a read started while offline
 * fails at once instead of waiting for the connection to return, so each read the admin asks for
 * costs one read of every name. Only a first page from a replica without the engine is retried.
 */
function useSearchedDirectConnectionPeers(search: string) {
  const profileContext = captureProfileRequestContext();
  return useInfiniteQuery({
    // Its own key, even for an empty search, so it never shares the live list's query and options.
    queryKey: [...peersKey(profileContext, search), "search"],
    enabled: search !== "" && profileContext !== null,
    queryFn: async ({ pageParam, signal }) => {
      const page = await readPeersPage(profileContext, { search, cursor: pageParam }, signal);
      if (pageParam === undefined && !page.engine_running) throw new SearchWithoutEngineError();
      return page;
    },
    ...peerPaging,
    retry: (failures, error) => error instanceof SearchWithoutEngineError && failures < 2,
    retryOnMount: false,
    networkMode: "always",
    staleTime: Infinity,
    gcTime: 0,
    refetchOnMount: false,
    refetchOnReconnect: false,
    refetchOnWindowFocus: false,
  });
}

/**
 * The connected devices as one list: the live pages without a search, or the pages of a search.
 * Load more adds the next page of the list shown.
 */
export function useDirectConnectionPeerList(search: string) {
  const query = search.trim();
  const live = useAdminDirectConnectionPeers();
  const searched = useSearchedDirectConnectionPeers(query);
  const list = query === "" ? live : searched;
  const shown = JSON.stringify(peersKey(captureProfileRequestContext(), query));
  const pages = list.data?.pages ?? [];
  // A failed Load more keeps the rows already shown; a failed read of the list hides them until a
  // read succeeds again.
  const loadMoreFailed = list.isFetchNextPageError;
  // A Load more pressed while the browser is offline fails at once and is not sent later. Through
  // the query it would pause, showing nothing, and run unasked when the connection returns; polls
  // still pause while offline.
  const [offlineClick, setOfflineClick] = useState<{ list: string; error: Error } | null>(null);

  return {
    rows: pages.flatMap((page) => page.items),
    /** The count of devices in the list shown: all devices, or those the search matches. */
    total: pages[0]?.total,
    /** The count of all devices, from the live first page, whatever the search. */
    liveTotal: live.data?.pages[0]?.total,
    hasMore: list.hasNextPage,
    isLoading: list.isLoading,
    error: loadMoreFailed ? null : list.error,
    loadMore: () => {
      if (list.isFetchingNextPage) return;
      if (!onlineManager.isOnline()) {
        setOfflineClick({ list: shown, error: new Error(t("web.common.ui.loadError.generic")) });
        return;
      }
      setOfflineClick(null);
      void list.fetchNextPage();
    },
    /** Reads the list shown again from its first page: a search never refetches on its own. */
    retry: () => {
      if (!list.isFetching) void list.refetch();
    },
    isRetrying: list.isFetching && !list.isFetchingNextPage,
    isLoadingMore: list.isFetchingNextPage,
    loadMoreError:
      offlineClick?.list === shown ? offlineClick.error : loadMoreFailed ? list.error : null,
  };
}

/** Reads the last completed check while visible; polling starts no new probes. */
export function useAdminDirectConnectionsStatus() {
  const pageActivity = usePageActivity();
  const queryClient = useQueryClient();
  const profileContext = captureProfileRequestContext();
  const queryKey = statusKey(profileContext);
  return useQuery({
    queryKey,
    enabled: profileContext !== null,
    queryFn: async ({ signal }) => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      const published = publicationCount(queryClient, queryKey);
      const result = await v2("GET /api/v2/admin/direct-connections/status", {
        profileContext,
        signal,
      });
      if (!isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      pollStarts.set(result, published);
      return result;
    },
    // Runs when React Query writes a fetch or setQueryData result to the cache. The decision
    // sits here, not in queryFn, so a refresh published after queryFn returns still wins.
    // A result with no mark (a refresh result) always publishes.
    structuralSharing: (cached, incoming) => {
      const started = pollStarts.get(incoming as object);
      if (
        cached !== undefined &&
        started !== undefined &&
        publicationCount(queryClient, queryKey) !== started
      )
        return cached;
      return replaceEqualDeep(cached, incoming);
    },
    staleTime: STATUS_POLL_INTERVAL,
    refetchInterval: pageActivity.canApplyRealtimeUpdates ? STATUS_POLL_INTERVAL : false,
  });
}

/** Runs one check without replay, publishing only to the initiating authority. */
export function useRefreshDirectConnections() {
  const queryClient = useQueryClient();
  const mutation = useMutation({
    retry: false,
    mutationFn: async (profileContext: ProfileRequestContextSnapshot | null) => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      const queryKey = statusKey(profileContext);
      await queryClient.cancelQueries({ queryKey, exact: true });
      if (!isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      const result = await v2("GET /api/v2/admin/direct-connections/status", {
        query: { refresh: true },
        profileContext,
        retryAuthentication: false,
      });
      if (!isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      return result;
    },
    onSuccess: (result, profileContext) => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext)) return;
      const queryKey = statusKey(profileContext);
      queryClient.setQueryData<DirectConnectionsStatus>(queryKey, result);
      recordPublication(queryClient, queryKey);
    },
  });
  return {
    ...mutation,
    mutate: () => mutation.mutate(captureProfileRequestContext()),
  };
}
