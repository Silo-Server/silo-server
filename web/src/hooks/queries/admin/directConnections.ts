import { useEffect, useRef, useState } from "react";
import {
  replaceEqualDeep,
  useMutation,
  useQuery,
  useQueryClient,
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
const PEERS_PAGE_SIZE = 50;

type DirectConnectionPeerPage = components["schemas"]["DirectConnectionPeerCollection"];
type PeerKey = Pick<DirectConnectionPeer, "user_id" | "device_id">;

/** The query key of a peers list: the live first page has an empty search. */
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
 * Lists the first page of the devices with a direct path to the API host now, while the page is
 * visible. Its total is the count of all devices. Pass `enabled: false` while the feature is off.
 */
export function useAdminDirectConnectionPeers({ enabled = true }: { enabled?: boolean } = {}) {
  const pageActivity = usePageActivity();
  const profileContext = captureProfileRequestContext();
  return useQuery({
    queryKey: peersKey(profileContext),
    enabled: enabled && profileContext !== null,
    queryFn: ({ signal }) => readPeersPage(profileContext, {}, signal),
    staleTime: STATUS_POLL_INTERVAL,
    refetchInterval: pageActivity.canApplyRealtimeUpdates ? STATUS_POLL_INTERVAL : false,
  });
}

/**
 * The first page of a search. Only the search text loads it: no interval, reconnect, window focus
 * or remount refetch, and a term that was left is dropped from the cache, so typing it again reads
 * a fresh page. A failed read is not retried, and a read started while offline fails at once
 * instead of waiting for the connection to return, so one term costs one read of every name.
 */
function useSearchedDirectConnectionPeers(search: string) {
  const profileContext = captureProfileRequestContext();
  return useQuery({
    queryKey: peersKey(profileContext, search),
    enabled: search !== "" && profileContext !== null,
    queryFn: ({ signal }) => readPeersPage(profileContext, { search }, signal),
    retry: false,
    retryOnMount: false,
    networkMode: "always",
    staleTime: Infinity,
    gcTime: 0,
    refetchOnMount: false,
    refetchOnReconnect: false,
    refetchOnWindowFocus: false,
  });
}

/** Orders account numbers, which the server sends as decimal strings, as the server sorts them. */
function compareUserIds(a: string, b: string) {
  if (a.length !== b.length) return a.length - b.length;
  return a < b ? -1 : a > b ? 1 : 0;
}

/** The server's order for peers: account, then device. */
function comparePeers(a: PeerKey, b: PeerKey) {
  const byUser = compareUserIds(a.user_id, b.user_id);
  if (byUser !== 0) return byUser;
  return a.device_id < b.device_id ? -1 : a.device_id > b.device_id ? 1 : 0;
}

/**
 * The pages Load more added after the first page of one list (one search term, one authority) in
 * one visit. A visit starts each time the list shown changes, so leaving a search and coming back
 * to it is a new visit with a fresh first page.
 */
interface AppendedPeerPages {
  /** The visit these pages belong to; pages of another visit are ignored. 0 is none. */
  visit: number;
  pages: DirectConnectionPeerPage[];
  /** The first page's last row when the first appended page was fetched; the pages follow it. */
  boundary: PeerKey | null;
}

const NO_PEER_PAGES: AppendedPeerPages = { visit: 0, pages: [], boundary: null };

interface LoadMorePeers {
  /** The visit that started the click; its result is dropped when another visit is shown. */
  visit: number;
  search: string;
  cursor: string;
  /** Replace every appended page instead of adding one (the reload). */
  replace: boolean;
  boundary: PeerKey | null;
  profileContext: ProfileRequestContextSnapshot;
}

/**
 * The connected devices as one list: the first page, then the pages Load more added. Without a
 * search the first page is the live one, polled every 15 s, and the appended pages never refresh.
 * A search loads its first page when the text changes. A click on Load more is the only other
 * fetch.
 *
 * Polls only move the first page, so a device that joins the list ahead of the appended rows can
 * push the first page's last row past where the appended rows begin and leave that device on no
 * page shown. Load more then reloads the page after the first page, in place of the appended
 * rows, instead of adding to them. It does the same when the appended pages ended the list and the
 * first page's count of devices no longer matches theirs.
 */
export function useDirectConnectionPeerList(search: string) {
  const query = search.trim();
  const profileContext = captureProfileRequestContext();
  const live = useAdminDirectConnectionPeers();
  const searched = useSearchedDirectConnectionPeers(query);
  const first = query === "" ? live : searched;
  const scope = JSON.stringify(peersKey(profileContext, query));
  // A new search, or a new authority, starts from its own first page: a new visit, and the pages of
  // the visit that was shown are dropped. Coming back to a list is a new visit as well, since its
  // first page is read again.
  const [shown, setShown] = useState({ scope, visit: 1 });
  let visit = shown.visit;
  if (shown.scope !== scope) {
    visit += 1;
    setShown({ scope, visit });
  }
  const [appended, setStored] = useState(NO_PEER_PAGES);
  if (appended.visit !== 0 && appended.visit !== visit) setStored(NO_PEER_PAGES);
  const currentVisit = useRef(visit);
  useEffect(() => {
    currentVisit.current = visit;
  }, [visit]);

  const more = useMutation({
    retry: false,
    // A click that fails while offline fails at once; it is not held for the connection to return.
    networkMode: "always",
    mutationFn: async (job: LoadMorePeers) => ({
      job,
      page: await readPeersPage(job.profileContext, { search: job.search, cursor: job.cursor }),
    }),
    onSuccess: ({ job, page }) => {
      // Another visit is shown now: the page's cursor belongs to a first page no longer shown.
      if (currentVisit.current !== job.visit) return;
      // A replica that does not run the engine has no devices: it answers any continuation with
      // an empty page and engine_running false. That page ends nothing; drop it, so the cursor and
      // the rows stay and Load more can ask again. An empty page from a replica that runs the
      // engine is a real end: no device past the cursor has a direct path to that engine now. A
      // page without the field counts as not running, the safe drop.
      if (page.items.length === 0 && !page.engine_running) return;
      setStored((prev) =>
        job.replace || prev.visit !== job.visit
          ? { visit: job.visit, pages: [page], boundary: job.boundary }
          : { ...prev, pages: [...prev.pages, page] },
      );
    },
  });
  const loadingMore = more.isPending && more.variables?.visit === visit;

  const firstPage = first.data;
  const firstLast = firstPage?.items.at(-1);
  const lastAppended = appended.pages.at(-1);
  const gap =
    query === "" &&
    appended.boundary !== null &&
    firstLast !== undefined &&
    firstPage?.page.next_cursor !== undefined &&
    comparePeers(firstLast, appended.boundary) < 0;
  // The appended pages ended the list, but the live first page counts a different number of
  // devices and still has more rows: a device joined or left after those pages were read, and the
  // end of the list may hold rows they do not show. A search's first page never refreshes, so it
  // has no change to see.
  const stale =
    query === "" &&
    lastAppended !== undefined &&
    lastAppended.page.has_more !== true &&
    firstPage?.page.next_cursor !== undefined &&
    firstPage.total !== lastAppended.total;
  const reload = gap || stale;
  const hasMore = reload || (lastAppended ?? firstPage)?.page.has_more === true;

  const seen = new Set<string>();
  const rows = [firstPage?.items ?? [], ...appended.pages.map((page) => page.items)]
    .flat()
    .filter((peer) => {
      const key = `${peer.user_id}/${peer.device_id}`;
      if (seen.has(key)) return false;
      seen.add(key);
      return true;
    });

  function loadMore() {
    if (!firstPage || !profileContext || loadingMore) return;
    const cursor = (reload ? firstPage : (lastAppended ?? firstPage)).page.next_cursor;
    if (!cursor) return;
    more.mutate({
      visit,
      search: query,
      cursor,
      replace: reload,
      boundary: firstLast ? { user_id: firstLast.user_id, device_id: firstLast.device_id } : null,
      profileContext,
    });
  }

  return {
    rows,
    /** The count of devices in the list shown: all devices, or those the search matches. */
    total: firstPage?.total,
    /** The count of all devices, from the live first page, whatever the search. */
    liveTotal: live.data?.total,
    hasMore,
    isLoading: first.isLoading,
    error: first.error,
    loadMore,
    isLoadingMore: loadingMore,
    loadMoreError: more.isError && more.variables?.visit === visit ? more.error : null,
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
