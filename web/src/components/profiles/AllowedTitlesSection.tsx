import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Plus, Search, X } from "lucide-react";
import type { BrowseItem } from "@/api/types";
import { PosterArt } from "@/components/calm/PosterTile";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { createCatalogSearchState, fetchCatalogPage } from "@/hooks/queries/catalog";
import { catalogKeys } from "@/hooks/queries/keys";
import {
  useAllowedCollections,
  useAllowedServerCollections,
  useAllowedTitles,
  useSetCollectionAllowance,
  useSetServerCollectionAllowance,
  useSetTitleAllowance,
  useTitleAllowanceCapabilityQuery,
} from "@/hooks/queries/titleAllowances";
import { useDebounce } from "@/hooks/useDebounce";
import { numberText, useT, type MessageKey } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";

const SEARCH_LIMIT = 10;
const SEARCH_DEBOUNCE_MS = 250;

/**
 * A list that could not load, with a retry: in place of a wrong empty state
 * when nothing loaded (`stale` false), or above the cached list when only a
 * refresh failed (`stale` true).
 */
function LoadError({
  staleKey,
  failedKey,
  stale,
  onRetry,
}: {
  staleKey: MessageKey;
  failedKey: MessageKey;
  stale: boolean;
  onRetry: () => void;
}) {
  const t = useT();
  return (
    <p role="alert" className="text-muted-foreground flex items-center gap-2 text-sm">
      {stale ? t(staleKey) : t(failedKey)}
      <Button type="button" variant="link" size="sm" onClick={onRetry}>
        {t("common.retry")}
      </Button>
    </p>
  );
}

function parseAllowedAt(value: string): number {
  const ms = Date.parse(value);
  return Number.isNaN(ms) ? 0 : ms;
}

function compareCodePointsDesc(a: string, b: string): number {
  if (a === b) return 0;
  return b > a ? 1 : -1;
}

/**
 * The profile editor's "Allowed titles" and "Allowed collections": what the
 * household's primary profile lets this limited profile watch above its
 * limit. Changes save at once, separately from the profile form.
 */
export function AllowedTitlesSection({ profileId }: { profileId: string }) {
  const t = useT();
  const titles = useAllowedTitles(profileId, true);
  const capability = useTitleAllowanceCapabilityQuery(true);
  const serverCollectionsAvailable = capability.data?.serverCollections === true;
  const collections = useAllowedCollections(profileId, true);
  const serverCollections = useAllowedServerCollections(profileId, serverCollectionsAvailable);
  const setTitle = useSetTitleAllowance();
  const setCollection = useSetCollectionAllowance();
  const setServerCollection = useSetServerCollectionAllowance();
  const allowedTitles = titles.data?.pages.flatMap((page) => page.items);
  // Marks the search results already allowed; titles on pages not loaded yet
  // show "Allow", and allowing one again changes nothing.
  const allowedIds = new Set((allowedTitles ?? []).map((item) => item.content_id));
  const mergedCollections = useMemo(() => {
    const personal = (collections.data ?? []).map((collection) => ({
      scope: "personal" as const,
      collection,
    }));
    const server = (serverCollections.data ?? []).map((collection) => ({
      scope: "server" as const,
      collection,
    }));
    return [...personal, ...server].sort(
      (a, b) =>
        parseAllowedAt(b.collection.allowed_at) - parseAllowedAt(a.collection.allowed_at) ||
        compareCodePointsDesc(a.collection.collection_id, b.collection.collection_id),
    );
  }, [collections.data, serverCollections.data]);
  const collectionsError = collections.isError || capability.isError || serverCollections.isError;
  const collectionsStale =
    collectionsError &&
    (!collections.isError || collections.data !== undefined) &&
    (!capability.isError || capability.data !== undefined) &&
    (!serverCollections.isError || serverCollections.data !== undefined);
  const retryCollections = () => {
    if (collections.isError) void collections.refetch();
    if (capability.isError) void capability.refetch();
    if (serverCollections.isError) void serverCollections.refetch();
  };

  return (
    <section className="border-border space-y-4 rounded-md border p-4">
      <div className="space-y-1">
        <h3 className="text-sm font-semibold">{t("web.profiles.allowedTitles.heading")}</h3>
        <p className="text-muted-foreground text-sm">{t("web.profiles.allowedTitles.hint")}</p>
      </div>

      <AddAllowedTitle
        allowedIds={allowedIds}
        onPick={(item) => setTitle.mutate({ profileId, itemId: item.content_id, allowed: true })}
      />

      {titles.isError ? (
        <LoadError
          staleKey="web.profiles.allowedTitles.titlesStale"
          failedKey="web.profiles.allowedTitles.titlesFailed"
          stale={titles.data !== undefined}
          onRetry={() => void titles.refetch()}
        />
      ) : null}
      {titles.isLoading ? (
        <p className="text-muted-foreground text-sm">{t("web.profiles.allowedTitles.loading")}</p>
      ) : titles.isError && !allowedTitles ? null : (allowedTitles ?? []).length === 0 ? (
        // Cards the acting profile can't see are left out of each page, so
        // an empty page is an empty list only when no page follows.
        titles.hasNextPage ? null : (
          <p className="text-muted-foreground text-sm">{t("web.profiles.allowedTitles.none")}</p>
        )
      ) : (
        // grid-cols-1 (like sm:grid-cols-2) holds the column to the list's width.
        // An implicit auto column grows to fit the longest name instead of cutting it.
        <ul
          aria-label={t("web.profiles.allowedTitles.heading")}
          className="grid grid-cols-1 gap-2 sm:grid-cols-2"
        >
          {(allowedTitles ?? []).map((item) => (
            <li
              key={item.content_id}
              className="border-border @container flex items-center gap-3 rounded-md border px-2 py-2"
            >
              {/* The poster hides when it would leave the title under 5rem
                  (poster, gaps, and button take 6rem), so on a narrow phone
                  with large text the year keeps clear of the remove button. */}
              <PosterArt
                posterUrl={item.poster_url || undefined}
                thumbhash={item.poster_thumbhash}
                className="ring-border/60 aspect-[2/3] w-9 shrink-0 rounded-md ring-1 ring-inset @max-[11rem]:hidden"
              />
              {/* The year sits under the title, as a collection's count does,
                  so the title has the whole width however narrow the row or
                  large the text. */}
              <span className="min-w-0 flex-1">
                <span dir="auto" className="bidi-text block truncate text-sm">
                  {item.title}
                </span>
                {item.year ? (
                  <span className="text-muted-foreground block text-xs">
                    {numberText(item.year)}
                  </span>
                ) : null}
              </span>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.profiles.allowedTitles.stopAllowing", { name: item.title })}
                disabled={setTitle.isPending}
                onClick={() =>
                  setTitle.mutate({ profileId, itemId: item.content_id, allowed: false })
                }
              >
                <X className="size-4" />
              </Button>
            </li>
          ))}
        </ul>
      )}
      {titles.hasNextPage ? (
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={titles.isFetchingNextPage}
          onClick={() => void titles.fetchNextPage()}
        >
          {titles.isFetchingNextPage
            ? t("web.profiles.allowedTitles.loading")
            : t("web.profiles.allowedTitles.showMore")}
        </Button>
      ) : null}

      {collectionsError ? (
        <LoadError
          staleKey="web.profiles.allowedTitles.collectionsStale"
          failedKey="web.profiles.allowedTitles.collectionsFailed"
          stale={collectionsStale}
          onRetry={retryCollections}
        />
      ) : null}
      {mergedCollections.length > 0 ? (
        <div className="space-y-2">
          <h4 className="text-sm font-medium">
            {t("web.profiles.allowedTitles.collectionsHeading")}
          </h4>
          {/* grid-cols-1: see the title list above. */}
          <ul
            aria-label={t("web.profiles.allowedTitles.collectionsHeading")}
            className="grid grid-cols-1 gap-2"
          >
            {mergedCollections.map(({ scope, collection }) => {
              const countParams = {
                count: collection.item_count,
                count_text: collection.item_count.toLocaleString(formatLocale()),
              };
              const subtitle =
                scope === "server"
                  ? collection.live
                    ? t("web.profiles.allowedTitles.serverTitleCount", countParams)
                    : t("web.profiles.allowedTitles.serverTitleCountPaused", countParams)
                  : collection.live
                    ? t("web.profiles.allowedTitles.titleCount", countParams)
                    : t("web.profiles.allowedTitles.titleCountPaused", countParams);
              const pending =
                scope === "server" ? setServerCollection.isPending : setCollection.isPending;
              const remove = () =>
                scope === "server"
                  ? setServerCollection.mutate({
                      profileId,
                      collectionId: collection.collection_id,
                      allowed: false,
                    })
                  : setCollection.mutate({
                      profileId,
                      collectionId: collection.collection_id,
                      allowed: false,
                    });
              return (
                <li
                  key={`${scope}:${collection.collection_id}`}
                  className="border-border flex items-center gap-3 rounded-md border px-3 py-2"
                >
                  <span className="min-w-0 flex-1">
                    <span dir="auto" className="block w-fit max-w-full truncate text-sm">
                      {collection.name}
                    </span>
                    <span className="text-muted-foreground block text-xs text-pretty break-words">
                      {subtitle}
                    </span>
                  </span>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    aria-label={t("web.profiles.allowedTitles.stopAllowing", {
                      name: collection.name,
                    })}
                    disabled={pending}
                    onClick={remove}
                  >
                    <X className="size-4" />
                  </Button>
                </li>
              );
            })}
          </ul>
        </div>
      ) : null}
    </section>
  );
}

/** A catalog search whose picks become allowances. Only movies and series are offered. */
function AddAllowedTitle({
  allowedIds,
  onPick,
}: {
  allowedIds: Set<string>;
  onPick: (item: BrowseItem) => void;
}) {
  const t = useT();
  const [query, setQuery] = useState("");
  const debounced = useDebounce(query.trim(), SEARCH_DEBOUNCE_MS);
  const searchState = useMemo(
    () => createCatalogSearchState("query", { q: debounced || undefined }),
    [debounced],
  );
  const results = useQuery({
    queryKey: [
      "allowedTitlePicker",
      catalogKeys.list({
        source: searchState.source,
        q: searchState.q,
        limit: SEARCH_LIMIT,
        offset: 0,
      }),
    ],
    queryFn: ({ signal }) => fetchCatalogPage(searchState, SEARCH_LIMIT, 0, { signal }),
    enabled: debounced.length > 0,
    staleTime: 30 * 1000,
  });
  const found = (results.data?.items ?? []).filter(
    (item) => item.type === "movie" || item.type === "series",
  );

  // A failed refresh keeps the results it already has and offers a retry;
  // only a search with nothing to show reports the failure in their place.
  const hasResults = results.data !== undefined;
  let status: string | null = null;
  if (debounced.length > 0) {
    if (results.isLoading) status = t("web.profiles.allowedTitles.searching");
    else if (results.isError && !hasResults) status = t("web.profiles.allowedTitles.searchFailed");
    else if (found.length === 0) status = t("web.profiles.allowedTitles.noMatch");
  }
  const staleResults = results.isError && hasResults;

  return (
    <div className="grid gap-2">
      <div className="relative">
        <Search
          aria-hidden
          className="text-muted-foreground absolute start-3 top-1/2 size-4 -translate-y-1/2"
        />
        <Input
          type="search"
          aria-label={t("web.profiles.allowedTitles.searchLabel")}
          placeholder={t("web.profiles.allowedTitles.searchPlaceholder")}
          className="ps-9"
          autoComplete="off"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
          // The section sits inside the profile form: Enter must not save it.
          onKeyDown={(event) => {
            if (event.key === "Enter") event.preventDefault();
          }}
        />
      </div>
      {status ? (
        <p role="status" className="text-muted-foreground text-[0.8125rem]">
          {status}
        </p>
      ) : null}
      {staleResults ? (
        <p role="status" className="text-muted-foreground flex items-center gap-2 text-[0.8125rem]">
          {t("web.profiles.allowedTitles.resultsStale")}
          <Button type="button" variant="link" size="sm" onClick={() => void results.refetch()}>
            {t("common.retry")}
          </Button>
        </p>
      ) : null}
      {!status && debounced.length > 0 ? (
        <ul
          aria-label={t("web.profiles.allowedTitles.results")}
          className="border-border divide-border max-h-52 divide-y overflow-y-auto rounded-xl border"
        >
          {found.map((item) => {
            const already = allowedIds.has(item.content_id);
            return (
              // Wraps like the allow-collection dialog's rows: when the title
              // would get under 5rem beside the button, the button moves to the
              // end of its own line, and its label wraps if that is too narrow,
              // hyphenating a long word ("Freigegeben" at 320 px with large text).
              <li
                key={item.content_id}
                className="flex flex-wrap items-center gap-2 px-3 py-2 text-sm"
              >
                {/* The year and type sit under the title, as in the list above,
                    so the title has the whole width however narrow the row or
                    large the text. */}
                <span className="min-w-[min(5rem,100%)] flex-1">
                  <span dir="auto" className="bidi-text block truncate">
                    {item.title}
                  </span>
                  <span className="text-muted-foreground block text-xs">
                    {[
                      item.year ? numberText(item.year) : null,
                      t("web.profiles.allowedTitles.resultType", { type: item.type }),
                    ]
                      .filter(Boolean)
                      .join(" · ")}
                  </span>
                </span>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="ms-auto h-auto min-h-8 max-w-full py-1 text-center hyphens-auto whitespace-normal"
                  disabled={already}
                  onClick={() => onPick(item)}
                >
                  {already ? null : <Plus className="size-3.5" />}
                  {/* min-w-0 lets a word with no hyphenation point (Bulgarian
                      has no dictionary) break rather than overflow the button. */}
                  <span className="min-w-0 break-words">
                    {already
                      ? t("web.profiles.allowedTitles.allowed")
                      : t("web.profiles.allowedTitles.allow")}
                  </span>
                </Button>
              </li>
            );
          })}
        </ul>
      ) : null}
    </div>
  );
}
