import { useCallback, useMemo, useState } from "react";
import { keepPreviousData, useInfiniteQuery, useQueryClient } from "@tanstack/react-query";

import { isNotFoundProblem } from "@/api/v2/request";
import { isInvalidTVCursor, readTVOnNowPage, type TVOnNowItem } from "@/api/v2/tv";
import { artworkQuery } from "@/lib/artworkWidths";
import { groupKey } from "@/lib/tv/groups";
import { noteServerClockOffset } from "@/lib/tv/serverClock";

import {
  lineupTicket,
  noteLineupRevision,
  retryTVRead,
  tvRead,
  useTVProfileId,
  usePersonalLineup,
} from "./tv";

/** Channels a page of the list holds: a few screens of rows, well under a page's size limit. */
export const LIST_PAGE = 60;
/** Pages held at once. Scrolling on drops the pages furthest behind, so a long scroll holds no more. */
export const LIST_PAGES_HELD = 8;

/** Which channels the list is of. */
export interface ListWindowRequest {
  collectionId?: string;
  favoritesOnly?: boolean;
  /** One of the lineup's groups, by the name the server lists it under. */
  group?: string;
  /** A search of channel names, call signs and numbers, as the server makes it. */
  q?: string;
}

/**
 * Where the list is opened. With neither, at its start. `seq` makes one
 * opening another: the same place asked for again is read again.
 */
export interface ListOpening {
  /** With this channel near the middle; a list that does not hold it opens at its start. */
  around?: string;
  /** At the first channel numbered this or after. Lineup order only: no collection, no search. */
  fromNumber?: string;
  /**
   * At this place in the list, from 0, whatever the list is (a search and a
   * collection too): its start, or with the list's count its last page. A
   * place past the end of a list that got shorter opens its last page.
   */
  offset?: number;
  seq: number;
}

interface PageParam {
  cursor?: string;
  around?: string;
  from_number?: string;
  offset?: number;
}

/**
 * A stretch of one of the profile's channel lists, with what each channel
 * shows now: opened anywhere in the list, and lengthened a page at a time
 * either way as the viewer scrolls. The server finds the place, searches and
 * counts, so the list costs the same for a hundred channels and for two
 * hundred thousand: nothing here reads a lineup through.
 *
 * Every row comes with its program, from the same page. A page read later
 * with a cursor is for the first page's instant.
 */
export function useTVListWindow(
  request: ListWindowRequest,
  opening: ListOpening,
  options?: { enabled?: boolean },
) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const includePersonal = usePersonalLineup();
  const { collectionId, favoritesOnly, group } = request;
  const q = request.q?.trim() || undefined;
  const { around, fromNumber, offset, seq } = opening;
  const query = useInfiniteQuery({
    // A list of its own, outside the roots a lineup or schedule change
    // reloads: a reload would follow cursors that are no longer good. The
    // list is opened again instead (see `refused`).
    queryKey: [
      "tv-list-window",
      profileId ?? "",
      collectionId ?? "",
      favoritesOnly ? "favorites" : "all",
      groupKey(group ?? ""),
      q ?? "",
      seq,
      around ?? "",
      fromNumber ?? "",
      offset ?? "",
      includePersonal,
    ] as const,
    initialPageParam: { around, from_number: fromNumber, offset } as PageParam,
    queryFn: async ({ pageParam, signal }) => {
      // Taken as the read starts: a late answer of an older lineup does not
      // take the cache's revision back. (A page is not read again for it: its
      // cursor is of its lineup, and the list is opened again on the change.)
      const ticket = lineupTicket(queryClient, profileId);
      const read = (place: PageParam) =>
        tvRead(queryClient, profileId, () =>
          readTVOnNowPage(
            {
              limit: LIST_PAGE,
              ...(includePersonal ? { include_personal: true } : {}),
              ...(collectionId ? { collection_id: collectionId } : {}),
              ...(favoritesOnly ? { favorites_only: true } : {}),
              ...(group ? { group } : {}),
              ...(q ? { q } : {}),
              // A row draws a logo and no other picture.
              logo_width: artworkQuery("tvOnNow").logo_width,
              // A cursor is a place in the list already: it goes alone.
              ...(place.cursor
                ? { cursor: place.cursor }
                : {
                    ...(place.around ? { around: place.around } : {}),
                    ...(place.from_number ? { from_number: place.from_number } : {}),
                    ...(place.offset !== undefined ? { offset: place.offset } : {}),
                  }),
            },
            signal,
          ),
        );
      let page;
      try {
        page = await read(pageParam);
      } catch (error) {
        // The list does not hold the channel (another group, not a favorite): from its start.
        if (!pageParam.around || pageParam.cursor || !isNotFoundProblem(error)) throw error;
        page = await read({});
      }
      // The place asked for is past the end of a list that got shorter: its last page.
      if (pageParam.offset && page.items.length === 0 && page.position?.previous_cursor)
        page = await read({ cursor: page.position.previous_cursor });
      if (!pageParam.cursor) noteServerClockOffset(Date.parse(page.server_time) - Date.now());
      if (page.lineup_revision)
        noteLineupRevision(queryClient, profileId, page.lineup_revision, ticket);
      return page;
    },
    getNextPageParam: (last): PageParam | undefined =>
      last.items.length && last.page?.has_more && last.page.next_cursor
        ? { cursor: last.page.next_cursor }
        : undefined,
    getPreviousPageParam: (first): PageParam | undefined =>
      first.position?.previous_cursor ? { cursor: first.position.previous_cursor } : undefined,
    maxPages: LIST_PAGES_HELD,
    enabled: options?.enabled ?? true,
    // The rows of the list before stay while the next one is on its way.
    placeholderData: keepPreviousData,
    // Never read again by itself: its cursors are good for minutes only.
    staleTime: Infinity,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    retry: retryTVRead,
  });

  const pages = query.data?.pages;
  const items = useMemo(() => {
    const out: TVOnNowItem[] = [];
    const seen = new Set<string>();
    for (const page of pages ?? [])
      for (const item of page.items) {
        if (seen.has(item.channel.id)) continue;
        seen.add(item.channel.id);
        out.push(item);
      }
    return out;
  }, [pages]);
  const first = pages?.[0];
  // TanStack keeps only the last request's error. Latch both failed cursors
  // until a retry succeeds, the page drops out or a new list opens.
  const [failed, setFailed] = useState<{ next: string | null; previous: string | null }>({
    next: null,
    previous: null,
  });
  const next =
    !query.isPlaceholderData && query.hasNextPage
      ? (pages?.at(-1)?.page?.next_cursor ?? null)
      : null;
  const previous =
    !query.isPlaceholderData && query.hasPreviousPage
      ? (first?.position?.previous_cursor ?? null)
      : null;
  const failedNext =
    (!query.isFetching && query.isFetchNextPageError) || next === failed.next ? next : null;
  const failedPrevious =
    (!query.isFetching && query.isFetchPreviousPageError) || previous === failed.previous
      ? previous
      : null;
  if (failedNext !== failed.next || failedPrevious !== failed.previous) {
    setFailed({ next: failedNext, previous: failedPrevious });
  }
  const { fetchNextPage, fetchPreviousPage } = query;
  /** Reads the page after the rows held, or before them; answers whether its cursor was refused. */
  const more = useCallback(
    async (direction: "next" | "previous") => {
      const result = await (direction === "next" ? fetchNextPage() : fetchPreviousPage());
      return result.isError && isInvalidTVCursor(result.error);
    },
    [fetchNextPage, fetchPreviousPage],
  );
  return {
    /** The rows held, in the list's order; undefined before the first answer. */
    items: pages ? items : undefined,
    /** Where the first row held is in the whole list, from 0. */
    offset: first?.position?.offset ?? 0,
    /** How many channels the whole list holds. */
    total: first?.position?.total ?? items.length,
    hasNext: query.hasNextPage,
    hasPrevious: query.hasPreviousPage,
    nextFailed: !!failedNext,
    previousFailed: !!failedPrevious,
    searchPartial: !!first?.search_partial,
    /** The rows shown are of the list asked for before; this one is on its way. */
    stale: query.isPlaceholderData,
    isPending: query.isPending,
    isFetching: query.isFetching,
    isError: query.isError && !query.isFetchNextPageError && !query.isFetchPreviousPageError,
    error: query.error,
    more,
  };
}
