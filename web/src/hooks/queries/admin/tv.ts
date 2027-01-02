import { useState } from "react";
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import {
  adminTvScope,
  captureAdminTvAuthority,
  getAdminTvProgramImages,
  getAdminTvSettings,
  listAdminTvChannelPage,
  listAdminTvScheduledChannels,
  listAdminTvCollections,
  type AdminTvChannelQuery,
} from "@/api/v2/adminTv";
import {
  listAdminTvSourceGroups,
  listAdminTvSources,
  TV_SOURCE_GROUP_PAGE,
} from "@/api/v2/adminTvLive";
import { useDebounce } from "@/hooks/useDebounce";

const STALE_TIME = 30_000;

export const adminTvKeys = {
  all: (scope = adminTvScope()) => ["admin", "tv", scope] as const,
  sources: (scope = adminTvScope()) => ["admin", "tv", scope, "live", "sources"] as const,
  settings: (scope = adminTvScope()) => ["admin", "tv", scope, "settings"] as const,
  programImages: (scope = adminTvScope()) => ["admin", "tv", scope, "program-images"] as const,
  channels: (scope = adminTvScope()) => ["admin", "tv", scope, "channels"] as const,
  collections: (scope = adminTvScope()) => ["admin", "tv", scope, "collections"] as const,
};

/**
 * The TV settings. While live channels are not known to be on, they are read
 * again once a minute: what waits for them starts by itself when the server is
 * back, or when they are switched on elsewhere.
 */
export function useAdminTvSettings() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminTvKeys.settings(adminTvScope(context)),
    queryFn: () => getAdminTvSettings(context ?? captureAdminTvAuthority()),
    enabled: context !== null,
    retry: false,
    staleTime: STALE_TIME,
    refetchInterval: ({ state }) =>
      state.data?.value.enabled && state.data.value.live_enabled ? false : 60_000,
  });
}

/** How guide pictures are saved now, and the space they take. */
export function useAdminTvProgramImages() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminTvKeys.programImages(adminTvScope(context)),
    queryFn: ({ signal }) => getAdminTvProgramImages(context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/**
 * The live sources. A page that shows how they are doing has them read again
 * by itself, as a scheduled refresh on the server changes their state and
 * counts with no action here; a picker, or a name to show, needs one read
 * (`everyMs` false).
 */
export function useAdminTvSources({
  enabled = true,
  everyMs = 30_000,
}: { enabled?: boolean; everyMs?: number | false } = {}) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminTvKeys.sources(adminTvScope(context)),
    queryFn: () => listAdminTvSources(context ?? captureAdminTvAuthority()),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: 15_000,
    refetchInterval: everyMs,
  });
}

/** Check for duplicate names each time the genre dialog opens. */
export function useAdminTvScheduledChannels() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminTvKeys.channels(adminTvScope(context)), "scheduled"] as const,
    queryFn: ({ signal }) =>
      listAdminTvScheduledChannels(context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null,
    retry: false,
    gcTime: 0,
  });
}

/**
 * One page of the channel list as the server filters, orders and counts it.
 * The page before stays on screen while the next one loads.
 */
export function useAdminTvChannelPage(query: AdminTvChannelQuery) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminTvKeys.channels(adminTvScope(context)), "page", query] as const,
    queryFn: ({ signal }) =>
      listAdminTvChannelPage(query, context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null,
    retry: false,
    staleTime: STALE_TIME,
    placeholderData: keepPreviousData,
  });
}

/**
 * The channels named, as they are stored now: the rows of the part of a
 * list a page holds by id and shows. An id that names no channel is not in
 * the answer. At most 200 ids. The read is of the set of ids, whatever
 * their order: the same channels put in another order are not read again.
 */
export function useAdminTvChannelsById(ids: readonly string[]) {
  const context = captureProfileRequestContext();
  const named = [...new Set(ids)].sort();
  return useQuery({
    queryKey: [...adminTvKeys.channels(adminTvScope(context)), "byId", named] as const,
    queryFn: async ({ signal }) => {
      const page = await listAdminTvChannelPage(
        { ids: named, limit: 200 },
        context ?? captureAdminTvAuthority(),
        signal,
      );
      return new Map(page.items.map((channel) => [channel.id, channel]));
    },
    enabled: context !== null && ids.length > 0,
    retry: false,
    staleTime: STALE_TIME,
    placeholderData: keepPreviousData,
  });
}

export function useAdminTvCollections({ enabled = true }: { enabled?: boolean } = {}) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminTvKeys.collections(adminTvScope(context)),
    queryFn: () => listAdminTvCollections(context ?? captureAdminTvAuthority()),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** Keep search input within the TV API byte limit without splitting a code point. */
export function tvSearchText(value: string) {
  const { read } = new TextEncoder().encodeInto(value, new Uint8Array(200));
  return value.slice(0, read);
}

/** Group searches start at the first page and retain only cursors for navigation. */
export function useAdminTvGroupPage<Cursor>() {
  const [typed, setTyped] = useState("");
  const q = useDebounce(typed.trim(), 250);
  const [cursors, setCursors] = useState<Cursor[]>([]);
  return {
    typed,
    q,
    searching: typed.trim() !== q,
    search: (value: string) => {
      setTyped(tvSearchText(value));
      setCursors([]);
    },
    cursor: cursors.at(-1),
    page: cursors.length + 1,
    previous: () => setCursors(cursors.slice(0, -1)),
    next: (cursor: Cursor) => setCursors([...cursors, cursor]),
  };
}

type GroupPosition = { source: string; cursor?: string };

/** An administrator's On Now row can use a group from any source. Keep a single
 * page of choices, moving to the next source once its predecessor runs out. */
export function useAdminTvGroupNames({ enabled = true }: { enabled?: boolean } = {}) {
  const context = captureProfileRequestContext();
  const browse = useAdminTvGroupPage<GroupPosition>();
  const sources = useAdminTvSources({ enabled, everyMs: false });
  const ids = sources.data?.map((source) => source.id) ?? [];
  const { q, cursor } = browse;
  const groups = useQuery({
    queryKey: [
      ...adminTvKeys.all(adminTvScope(context)),
      "live",
      "groupNames",
      ids,
      q,
      cursor,
    ] as const,
    queryFn: async ({ signal }) => {
      const authority = context ?? captureAdminTvAuthority();
      const names = new Set<string>();
      let next: GroupPosition | undefined;
      const start = cursor ? Math.max(0, ids.indexOf(cursor.source)) : 0;
      for (const id of ids.slice(start)) {
        const page = await listAdminTvSourceGroups(
          id,
          {
            limit: TV_SOURCE_GROUP_PAGE - names.size,
            q,
            cursor: cursor?.source === id ? cursor.cursor : undefined,
          },
          authority,
          signal,
        );
        for (const group of page.items) if (group.name) names.add(group.name);
        if (page.nextCursor) {
          next = { source: id, cursor: page.nextCursor };
          break;
        }
        if (names.size >= TV_SOURCE_GROUP_PAGE) {
          const source = ids[ids.indexOf(id) + 1];
          if (source) next = { source };
          break;
        }
      }
      return { items: [...names].sort((a, b) => a.localeCompare(b)), next };
    },
    enabled: enabled && context !== null && sources.isSuccess && !browse.searching,
    retry: false,
    staleTime: STALE_TIME,
  });
  return {
    ...browse,
    data: groups.data?.items,
    nextCursor: groups.data?.next,
    isPending: !sources.isError && (groups.isPending || browse.searching),
    isError: sources.isError || groups.isError,
    refetch: sources.isError ? sources.refetch : groups.refetch,
  };
}

/**
 * Marks every page of the channel list read so far stale: the next one
 * shown is read from the server, not taken from what a page held. For a
 * Retry, which must not answer with the page, or the cursor, that failed.
 * Nothing is read by this alone, so the page that failed is not asked for
 * again on its way out.
 */
export function useRefreshAdminTvChannelPages() {
  const queryClient = useQueryClient();
  return () =>
    queryClient.invalidateQueries({
      queryKey: [...adminTvKeys.channels(), "page"] as const,
      refetchType: "none",
    });
}

/** Marks every TV list stale after a write: channels and collections name each other. */
export function useInvalidateAdminTv() {
  const queryClient = useQueryClient();
  return () => queryClient.invalidateQueries({ queryKey: adminTvKeys.all() });
}
