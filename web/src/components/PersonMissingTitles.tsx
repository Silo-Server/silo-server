import { useCallback, useEffect, useMemo, useRef } from "react";
import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query";
import { CircleCheck, RefreshCw } from "lucide-react";

import { getPersonMissingTitles } from "@/api/v2/people";
import { V2ProblemError } from "@/api/v2/request";
import RequestPosterCard from "@/components/RequestPosterCard";
import { LoadMoreOnScroll } from "@/components/LoadMoreOnScroll";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { personKeys, requestKeys } from "@/hooks/queries/keys";
import { dropPersonMissingLists } from "@/hooks/queries/people";
import { readQueryAgain } from "@/components/realtimeCatalogInvalidation";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useSubmitMediaRequest } from "@/hooks/useSubmitMediaRequest";
import { useUICustomization } from "@/hooks/useUICustomization";
import { useWatchlistTitleToggle } from "@/hooks/useWatchlistTitleToggle";
import { useT } from "@/i18n";
import { cardGridClasses } from "@/lib/uiCustomization";

/** A list held empty after the server refused it; see below. */
const HELD_LIST = { pages: [], pageParams: [] };

/**
 * A person's movies and series the library does not have, as Discover cards
 * with the person's roles and a hover Request action. The list stays when
 * requests are off; only the action goes, and one note says why.
 */
export default function PersonMissingTitles({
  personId,
  tmdbId,
  mediaType,
}: {
  personId: string;
  tmdbId?: string;
  mediaType: "movie" | "series" | undefined;
}) {
  const t = useT();
  const { cardPresentation } = useUICustomization();
  const gridClasses = cardGridClasses(cardPresentation.poster_size);
  const { submit, isSubmitting } = useSubmitMediaRequest();
  const watchlist = useWatchlistTitleToggle();
  // The list refreshes on window focus; the status that decides whether its
  // cards can request follows, so the two do not disagree.
  const featureStatus = useRequestFeatureStatus({ refetchOnWindowFocus: true });
  const queryClient = useQueryClient();
  const ownKey = useMemo(
    () => requestKeys.personMissing(personId, mediaType, tmdbId),
    [personId, mediaType, tmdbId],
  );
  const query = useInfiniteQuery({
    queryKey: ownKey,
    // A refused cursor is refused again; the list starts over instead.
    retry: (failureCount, failure) => {
      if (failure instanceof V2ProblemError && failure.problemType === "invalid_cursor") {
        return false;
      }
      // Otherwise the client's own policy, read the way TanStack reads it.
      const retry = queryClient.getDefaultOptions().queries?.retry;
      if (typeof retry === "function") return retry(failureCount, failure);
      if (typeof retry === "number") return failureCount < retry;
      return retry ?? failureCount < 3;
    },
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      getPersonMissingTitles(personId, mediaType, pageParam, { signal }),
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: (last, _pages, _lastParam, params) =>
      last.page?.next_cursor && !params.includes(last.page.next_cursor)
        ? last.page.next_cursor
        : undefined,
    staleTime: 5 * 60 * 1000,
    // A scan marks the list stale without reloading it; coming back to the
    // window picks that up.
    refetchOnWindowFocus: true,
  });
  // The list pages live, so a title whose release date changed between pages
  // can come back on a later one; it shows once, where it was first read.
  const items = useMemo(() => {
    const seen = new Set<string>();
    return (query.data?.pages.flatMap((page) => page.items) ?? []).filter((item) => {
      const key = `${item.media_type}-${item.tmdb_id}`;
      if (seen.has(key)) return false;
      seen.add(key);
      return true;
    });
  }, [query.data]);
  // A list loaded while requests were off reads requests_disabled; once the
  // status says they are on, reload it (once per list and status answer, so
  // a server that still refuses cannot loop).
  const requestsOn = !featureStatus.isError && featureStatus.data?.requests_enabled === true;
  const listSaysOff = items.some((item) => item.request.reason === "requests_disabled");
  const reloadedFor = useRef<string | null>(null);
  const { refetch, isFetchNextPageError, error } = query;
  const listKey = `${personId}:${mediaType ?? "all"}:${tmdbId ?? ""}`;
  const reloadKey = `${listKey}:${featureStatus.dataUpdatedAt}`;
  useEffect(() => {
    if (!requestsOn || !listSaysOff || reloadedFor.current === reloadKey) {
      return;
    }
    reloadedFor.current = reloadKey;
    void refetch();
  }, [requestsOn, listSaysOff, reloadKey, refetch]);
  // A cursor the server refuses, on a next page or within a refresh (the
  // viewer's access, or the person's TMDB link, changed since the first
  // page), cannot be retried: drop the pages and start from the first one, so
  // a failed restart shows the load error rather than the refused cursor.
  // Every other cached list may have been read under the old access too, so
  // it goes as well. That happens once per list on its own; a server that
  // keeps refusing leaves the retry, which starts over again, to the viewer,
  // and the titles stay hidden meanwhile.
  const restartedFor = useRef<string | null>(null);
  const cursorRefused =
    query.isError && error instanceof V2ProblemError && error.problemType === "invalid_cursor";
  const startOver = useCallback(() => {
    void dropPersonMissingLists(queryClient, { reload: ownKey });
  }, [queryClient, ownKey]);
  // Past the one automatic restart, a refusal still drops the pages it
  // refused (and every other cached list), and the list is held empty behind
  // the retry, so no later cache update can show them again. A reload of the
  // held list (a request event, a stale return) reads its first page afresh.
  const { errorUpdatedAt } = query;
  useEffect(() => {
    if (!cursorRefused) return;
    if (restartedFor.current !== listKey) {
      restartedFor.current = listKey;
      startOver();
      return;
    }
    void dropPersonMissingLists(queryClient, { keep: ownKey });
    queryClient.setQueryData(ownKey, HELD_LIST);
  }, [cursorRefused, errorUpdatedAt, listKey, startOver, queryClient, ownKey]);
  // A refusal of the list itself (a request block, or a person the profile
  // can no longer see, that no event reported) drops the titles read so far,
  // in every cached list (a hidden person can mean a lowered rating limit,
  // which changes other people's lists too), so no later failure or filter
  // switch brings them back; what decides whether the view shows is read again: the
  // request-block check, or the person. The shown list is held empty behind
  // the retry: resetting it would read it again at once.
  const refusal =
    query.isError &&
    error instanceof V2ProblemError &&
    (error.problemType === "permission_denied" || error.problemType === "not_found")
      ? error.problemType
      : null;
  useEffect(() => {
    if (!refusal) return;
    void dropPersonMissingLists(queryClient, { keep: ownKey });
    // A first read that was refused holds no titles to drop.
    if (queryClient.getQueryData(ownKey) !== undefined) {
      queryClient.setQueryData(ownKey, HELD_LIST);
    }
    void readQueryAgain(
      queryClient,
      refusal === "permission_denied"
        ? requestKeys.personMissingCapability()
        : personKeys.detail(personId),
    );
  }, [refusal, errorUpdatedAt, queryClient, personId, ownKey]);

  // A read always holds at least one page, so no pages means held.
  const held = query.data?.pages.length === 0;
  if (query.isLoading || (held && query.isFetching)) {
    return (
      <div className={gridClasses} aria-hidden>
        {Array.from({ length: 12 }).map((_, index) => (
          <Skeleton key={index} className="aspect-[2/3] w-full rounded-xl" />
        ))}
      </div>
    );
  }

  const loadFailed = (padding: string) => (
    <div
      className={`search-paint-surface flex flex-col items-center justify-center gap-3 rounded-2xl border px-4 text-center ${padding}`}
      role="alert"
    >
      <p className="font-medium">{t("web.person.missingLoadFailed")}</p>
      <Button
        variant="outline"
        size="sm"
        onClick={() => (cursorRefused || held ? startOver() : void refetch())}
      >
        <RefreshCw className="size-4" />
        {t("common.retry")}
      </Button>
    </div>
  );
  // A failed later page keeps the titles read so far; only a failed first
  // page replaces the grid. A failed refresh keeps the list it had, with a
  // retry above it, whether or not the list has more to load.
  if (!query.data || refusal || cursorRefused || held) return loadFailed("py-16");
  const refreshFailed = query.isRefetchError ? loadFailed("py-6") : null;

  const linked = query.data.pages[0]?.tmdb_linked ?? false;
  if (!linked || items.length === 0) {
    return (
      <div className="space-y-4">
        {refreshFailed}
        <div className="flex flex-col items-center justify-center gap-3 rounded-2xl border border-dashed px-4 py-16 text-center">
          {linked ? (
            <CircleCheck className="text-muted-foreground size-8" strokeWidth={1.5} aria-hidden />
          ) : null}
          <p className="text-muted-foreground max-w-md text-sm">
            {linked ? t("web.person.missingEmpty") : t("web.person.missingUnlinked")}
          </p>
        </div>
      </div>
    );
  }

  // A title requested before requests were turned off reads
  // already_requested, and a list cached before then still reads requestable,
  // so the feature status decides as well. Until it loads, and while its last
  // read failed (the answer kept may predate an access change), cards stay inert.
  const requestsOff =
    (!featureStatus.isError && featureStatus.data?.requests_enabled === false) || listSaysOff;
  const canRequest =
    !featureStatus.isError && featureStatus.data?.requests_enabled === true && !requestsOff;

  return (
    <div className="space-y-4">
      {refreshFailed}
      {featureStatus.isError ? (
        <div
          className="text-muted-foreground flex flex-wrap items-center gap-3 text-sm"
          role="alert"
        >
          <p>{t("web.person.missingRequestStatusFailed")}</p>
          <Button variant="outline" size="sm" onClick={() => void featureStatus.refetch()}>
            <RefreshCw className="size-4" />
            {t("common.retry")}
          </Button>
        </div>
      ) : requestsOff ? (
        <p className="text-muted-foreground text-sm">{t("web.person.missingRequestsOff")}</p>
      ) : null}
      <div className={gridClasses}>
        {items.map((item) => (
          <RequestPosterCard
            key={`${item.media_type}-${item.tmdb_id}`}
            variant="discover"
            item={item}
            detail={item.roles.join(", ")}
            linked={canRequest}
            onRequest={canRequest ? () => submit(item) : undefined}
            isRequesting={isSubmitting(item)}
            // Watchlist titles are refused while requests are off.
            onToggleWatchlist={
              canRequest && watchlist.enabled ? () => watchlist.toggle(item) : undefined
            }
            isWatchlistPending={watchlist.isPending(item)}
            fluid
          />
        ))}
      </div>
      {/* Reading the next page during a refresh would cancel the refresh and
          mix old and new pages, so the end of the grid waits for it. After a failed
          refresh it waits for the retry: a next page would mark the pages
          that failed to refresh fresh and drop the retry. */}
      {(query.isFetching && !query.isFetchingNextPage) || query.isRefetchError ? null : (
        <LoadMoreOnScroll
          hasNextPage={query.hasNextPage}
          isFetchingNextPage={query.isFetchingNextPage}
          isError={isFetchNextPageError}
          onLoadMore={() => void query.fetchNextPage()}
          errorMessage={t("web.requests.results.loadMoreFailed")}
          showSpinner
        />
      )}
    </div>
  );
}
