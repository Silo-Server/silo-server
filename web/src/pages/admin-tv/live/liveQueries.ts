import { useEffect, useRef, useState } from "react";
import {
  keepPreviousData,
  useInfiniteQuery,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { adminTvScope, captureAdminTvAuthority } from "@/api/v2/adminTv";
import {
  getAdminTvJob,
  getAdminTvPerformance,
  listAdminTvGuideChannels,
  listAdminTvGuideSources,
  listAdminTvSourceChannelPage,
  listAdminTvSourceGroups,
  listAdminTvStreams,
  lookupAdminTvSourceGroups,
  type AdminTvJob,
  type AdminTvSourceChannel,
  type AdminTvSourceChannelQuery,
  type AdminTvStreams,
} from "@/api/v2/adminTvLive";
import { adminTvKeys, useAdminTvSettings } from "@/hooks/queries/admin/tv";
export { useAdminTvSources } from "@/hooks/queries/admin/tv";

import { followJob, hasGuide, JobStillRunning } from "./liveLogic";

const STALE_TIME = 15_000;
// The lists are read again while a page shows them: a scheduled refresh on
// the server changes a source's state and counts with no action here.
const LIST_EVERY_MS = 30_000;
const RETRY_EVERY_MS = 60_000;

export const adminTvLiveKeys = {
  guideSources: (scope = adminTvScope()) =>
    [...adminTvKeys.all(scope), "live", "guideSources"] as const,
  sourceChannels: (id: string, scope = adminTvScope()) =>
    [...adminTvKeys.all(scope), "live", "sourceChannels", id] as const,
  sourceGroups: (id: string, scope = adminTvScope()) =>
    [...adminTvKeys.all(scope), "live", "sourceGroups", id] as const,
  streams: (scope = adminTvScope()) => [...adminTvKeys.all(scope), "live", "streams"] as const,
  guideChannels: (id: string, scope = adminTvScope()) =>
    [...adminTvKeys.all(scope), "live", "guideChannels", id] as const,
  guideSuggestions: (channelId: string, scope = adminTvScope()) =>
    [...adminTvKeys.all(scope), "live", "guideSuggestions", channelId] as const,
  // Not under the TV lists' key: a write marks those stale, and must not
  // send another search of the server's network.
  discoveredTuners: (scope = adminTvScope()) => ["admin", "tvDiscoveredTuners", scope] as const,
  performance: (scope = adminTvScope()) =>
    [...adminTvKeys.all(scope), "live", "performance"] as const,
};

export function useAdminTvGuideSources({
  enabled = true,
  everyMs = LIST_EVERY_MS,
}: { enabled?: boolean; everyMs?: number } = {}) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminTvLiveKeys.guideSources(adminTvScope(context)),
    queryFn: () => listAdminTvGuideSources(context ?? captureAdminTvAuthority()),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
    refetchInterval: everyMs,
  });
}

/**
 * One page of a source's channels, filtered, searched and paged by the
 * server. It is read when shown and after a write, not on a timer: a source
 * can hold tens of thousands of channels. A read the page no longer shows is
 * cancelled, and the page shown stays until the next arrives.
 */
export function useAdminTvSourceChannelPage(id: string, query: AdminTvSourceChannelQuery) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminTvLiveKeys.sourceChannels(id, adminTvScope(context)), query] as const,
    queryFn: ({ signal }) =>
      listAdminTvSourceChannelPage(id, query, context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null,
    retry: false,
    staleTime: STALE_TIME,
    placeholderData: keepPreviousData,
  });
}

/** The channels a guide source's document names, those holding `q`, a page at a time. */
export function useAdminTvGuideChannels(id: string, q: string, enabled: boolean) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [...adminTvLiveKeys.guideChannels(id, adminTvScope(context)), q] as const,
    queryFn: ({ pageParam, signal }) =>
      listAdminTvGuideChannels(
        id,
        { q, cursor: pageParam },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor,
    enabled: enabled && context !== null,
    retry: false,
    staleTime: 60_000,
  });
}

/**
 * Reads what a source brings again once the source says it was refreshed since
 * `queryKeys` were read, whoever or whatever started that refresh.
 */
export function useRereadAfterRefresh(
  lastRefreshAt: string | undefined,
  ...queryKeys: (readonly unknown[])[]
) {
  const queryClient = useQueryClient();
  const read = useRef(lastRefreshAt);
  useEffect(() => {
    if (read.current === lastRefreshAt) return;
    read.current = lastRefreshAt;
    for (const queryKey of queryKeys) void queryClient.invalidateQueries({ queryKey });
  });
}

/** Only the visible page of groups, shared by the source filter and the follow list. */
export function useAdminTvSourceGroups(
  id: string,
  { q = "", cursor }: { q?: string; cursor?: string } = {},
  enabled = true,
) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [
      ...adminTvLiveKeys.sourceGroups(id, adminTvScope(context)),
      "page",
      q,
      cursor,
    ] as const,
    queryFn: ({ signal }) =>
      listAdminTvSourceGroups(id, { q, cursor }, context ?? captureAdminTvAuthority(), signal),
    enabled: enabled && context !== null && id !== "",
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** Refresh only the groups whose counts preview a pending change. */
export function useAdminTvSourceGroupCounts(id: string, groups: string[], preview = false) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [
      ...adminTvLiveKeys.sourceGroups(id, adminTvScope(context)),
      "counts",
      groups,
    ] as const,
    queryFn: ({ signal }) =>
      lookupAdminTvSourceGroups(id, groups, context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null && groups.length > 0,
    retry: false,
    staleTime: preview ? 0 : STALE_TIME,
    // Every selection has its own key. Discard previews superseded by a new selection.
    gcTime: preview ? 0 : STALE_TIME,
    refetchInterval: preview ? 10_000 : false,
  });
}

const NOTHING_LIVE: AdminTvStreams = {
  ingests: [],
  resting: [],
  viewers: [],
  first_to_stop: [],
  scratch_bytes: 0,
  scratch_budget_bytes: 0,
};

/** Whether live channels are on: the feature and its live part. Undefined until the settings are read. */
export function useLiveChannelsOn(): boolean | undefined {
  const settings = useAdminTvSettings().data?.value;
  return settings && settings.enabled && settings.live_enabled;
}

/** The read of what is being watched, for a page that needs it at one moment. */
export const liveStreamsQuery = (context: ReturnType<typeof captureProfileRequestContext>) => ({
  queryKey: adminTvLiveKeys.streams(adminTvScope(context)),
  queryFn: ({ signal }: { signal: AbortSignal }) =>
    listAdminTvStreams(context ?? captureAdminTvAuthority(), signal),
});

/**
 * What is being watched live now. Every page shares this one read, twice a
 * minute while something shows it. While live channels are off nothing is
 * read and nobody is watching, whatever an earlier answer said.
 */
export function useAdminTvStreams() {
  const context = captureProfileRequestContext();
  const settings = useAdminTvSettings();
  const on = useLiveChannelsOn();
  const query = useQuery({
    ...liveStreamsQuery(context),
    enabled: on === true && context !== null,
    retry: false,
    staleTime: 0,
    // After a failure it asks again, less often: a server that came back is
    // seen, and one without the list is not asked twice a minute.
    refetchInterval: (query) => (query.state.status === "error" ? RETRY_EVERY_MS : LIST_EVERY_MS),
  });
  if (on === false)
    return {
      data: NOTHING_LIVE,
      error: null,
      isError: false,
      isPending: false,
      isFetchedAfterMount: true,
      refetch: async () => ({ data: NOTHING_LIVE }),
    };
  const error = query.error ?? (on === undefined ? settings.error : null);
  return {
    data: query.data,
    error,
    isError: error !== null,
    isPending: error === null && query.isPending,
    isFetchedAfterMount: query.isFetchedAfterMount,
    refetch: async (): Promise<{ data: AdminTvStreams | undefined }> => {
      if (on) return query.refetch();
      // The read waits for the settings: it starts by itself once they are here.
      await settings.refetch();
      return { data: undefined };
    },
  };
}

/**
 * How many people watch a live channel now, and over how many streams. They
 * are not playback sessions, which have a media file.
 */
export function useAdminTvLiveCounts() {
  const { data } = useAdminTvStreams();
  const running = (list: readonly { state: string }[] = []) =>
    list.filter((entry) => entry.state !== "ended").length;
  return { viewers: running(data?.viewers), streams: running(data?.ingests) };
}

/** How live channels have played lately. Read again each time the page is opened. */
export function useAdminTvPerformance() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminTvLiveKeys.performance(adminTvScope(context)),
    queryFn: ({ signal }) => getAdminTvPerformance(context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null,
    retry: false,
    staleTime: 0,
  });
}

/** Marks the live lists stale: a write or a finished refresh changed them. */
export function useInvalidateAdminTvLive() {
  const queryClient = useQueryClient();
  return () => queryClient.invalidateQueries({ queryKey: [...adminTvKeys.all(), "live"] });
}

type RefreshResult =
  | { phase: "done"; job: AdminTvJob }
  /** The server no longer knows the job. */
  | { phase: "unknown" }
  /** Still running when the page stopped following it. Not a failure either. */
  | { phase: "stillRunning" }
  | { phase: "error"; error: unknown };

export type RefreshState =
  | { phase: "idle" }
  | { phase: "starting" }
  | { phase: "running"; job: AdminTvJob }
  | { phase: "reading" }
  | { phase: "readFailed"; result: RefreshResult; retry: () => void }
  | RefreshResult;

/**
 * One refresh at a time: starts it, follows its job, and calls `onSettled`
 * when the job ends or the server no longer knows it, so the page reads the
 * source again either way.
 */
export function useRefreshJob(
  start: (force: boolean) => Promise<AdminTvJob>,
  onSettled: () => Promise<void>,
) {
  const [state, setState] = useState<RefreshState>({ phase: "idle" });
  const controller = useRef<AbortController | null>(null);
  const settled = useRef(onSettled);
  useEffect(() => {
    settled.current = onSettled;
  });
  useEffect(() => () => controller.current?.abort(), []);

  // Retry only the status read. A forced refresh must never be submitted twice.
  async function readStatus(result: RefreshResult) {
    if (controller.current) return;
    const mine = new AbortController();
    controller.current = mine;
    setState({ phase: "reading" });
    try {
      await settled.current();
      if (!mine.signal.aborted) setState(result);
    } catch {
      if (!mine.signal.aborted)
        setState({ phase: "readFailed", result, retry: () => void readStatus(result) });
    } finally {
      if (controller.current === mine) controller.current = null;
    }
  }

  /** With `force`, what the refresh reads is applied even when it is held. */
  async function refresh(force = false) {
    if (controller.current) return;
    const mine = new AbortController();
    controller.current = mine;
    const authority = captureAdminTvAuthority();
    setState({ phase: "starting" });
    let result: RefreshResult;
    try {
      const first = await start(force);
      if (mine.signal.aborted) return;
      setState({ phase: "running", job: first });
      const done = await followJob(first, (id, signal) => getAdminTvJob(id, authority, signal), {
        signal: mine.signal,
        onUpdate: (job) => setState({ phase: "running", job }),
      });
      result = done ? { phase: "done", job: done } : { phase: "unknown" };
    } catch (error) {
      if (mine.signal.aborted) return;
      result =
        error instanceof JobStillRunning ? { phase: "stillRunning" } : { phase: "error", error };
    } finally {
      if (controller.current === mine) controller.current = null;
    }
    if (!mine.signal.aborted) await readStatus(result);
  }

  return {
    state,
    refresh,
    running: state.phase === "running" || state.phase === "starting" || state.phase === "reading",
  };
}

/**
 * Puts a channel as it was just written into the pages that list it, and takes
 * it out of those whose guide filter it no longer meets, before they are read again.
 */
export function useWriteSourceChannel(sourceId: string) {
  const cache = useQueryClient();
  return (written: AdminTvSourceChannel) => {
    for (const { queryKey } of cache
      .getQueryCache()
      .findAll({ queryKey: adminTvLiveKeys.sourceChannels(sourceId) })) {
      const { matched, match } = (queryKey.at(-1) ?? {}) as AdminTvSourceChannelQuery;
      const kept =
        (matched === undefined || matched === hasGuide(written)) &&
        (match === undefined || match === written.guide.match);
      cache.setQueryData<Awaited<ReturnType<typeof listAdminTvSourceChannelPage>>>(
        queryKey,
        (page) =>
          page?.items.some((row) => row.channel_id === written.channel_id)
            ? {
                ...page,
                items: page.items.flatMap((row) =>
                  row.channel_id !== written.channel_id
                    ? [row]
                    : kept
                      ? // The answer to a write carries no logo address.
                        [{ ...written, logo_url: written.logo_url ?? row.logo_url }]
                      : [],
                ),
                matching: page.matching === undefined || kept ? page.matching : page.matching - 1,
              }
            : page,
      );
    }
  };
}
