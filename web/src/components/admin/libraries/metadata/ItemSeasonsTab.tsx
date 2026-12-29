// The Seasons & episodes tab of the Edit Metadata workspace: season strip,
// season summary card, episode list, episode edit dialog, and still lock toggle.
import { memo, useDeferredValue, useMemo, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  ChevronLeft,
  ChevronRight,
  ImageIcon,
  Loader2,
  Lock,
  RotateCw,
  Search,
  X,
} from "lucide-react";
import type { EpisodeListItem, ItemDetail } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import {
  fetchCatalogItemDetail,
  fetchCatalogSeasonEpisodes,
  prefetchCatalogItemDetail,
  useCatalogItemDetail,
  useCatalogSeasonEpisodes,
  useCatalogSeriesSeasons,
} from "@/hooks/queries/catalogRead";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import EditMetadataDialog, { type SectionRequest } from "@/components/EditMetadataDialog";
import { FIELD_IMAGES, FIELD_STILL, type Section } from "@/components/EditMetadataDialog.form";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { TablePagination } from "@/components/ui/pagination";
import { Skeleton } from "@/components/ui/skeleton";
import { numberText, useT } from "@/i18n";
import { episodeOwnTitle } from "@/lib/episodeCardLabels";
import { formatDate } from "@/lib/datetime";
import { cn } from "@/lib/utils";
import { EPISODES_PER_PAGE } from "@/pages/ItemDetail/seriesNavigation";
import { ClampedBidiParagraph, RefreshErrorNotice, SlotLockToggle } from "./metadataControls";

const SEPARATOR = "·";
const FADE_IN = "animate-in fade-in duration-300 motion-reduce:animate-none";
const EMPTY_ENTRIES: EpisodeRowEntry[] = [];
const EPISODE_CODE_RE = /^(?:s(\d+)\s*)?(?:e(?:p(?:isode)?)?\.?|#)?\s*(\d+)$/i;

interface EpisodeRowEntry {
  content_id: string;
  season_number: number;
  episode_number: number;
  title: string;
  overview: string;
  air_date: string | null;
  still_url: string;
  is_spanned: boolean;
}

function expandEpisodeEntries(episodes: EpisodeListItem[]): EpisodeRowEntry[] {
  const seen = new Set<string>();
  const rows: EpisodeRowEntry[] = [];
  for (const ep of episodes) {
    if (!seen.has(ep.content_id)) {
      seen.add(ep.content_id);
      rows.push({
        content_id: ep.content_id,
        season_number: ep.season_number,
        episode_number: ep.episode_number,
        title: ep.title,
        overview: ep.overview,
        air_date: ep.air_date,
        still_url: ep.still_url,
        is_spanned: false,
      });
    }
    for (const part of ep.spanned_episodes ?? []) {
      if (seen.has(part.content_id)) continue;
      seen.add(part.content_id);
      rows.push({
        content_id: part.content_id,
        season_number: ep.season_number,
        episode_number: part.episode_number,
        title: part.title,
        overview: part.overview ?? "",
        // Spanned episodes in the season list payload do not include their own
        // air_date or still_url; never inherit the first episode's values.
        air_date: null,
        still_url: "",
        is_spanned: true,
      });
    }
  }
  return rows;
}

function filterEpisodeEntries(entries: EpisodeRowEntry[], query: string): EpisodeRowEntry[] {
  const term = query.trim().toLowerCase();
  if (!term) return entries;
  const code = EPISODE_CODE_RE.exec(term);
  const searchText = !code || /^\d+$/.test(term);
  const exact: EpisodeRowEntry[] = [];
  const matches: EpisodeRowEntry[] = [];
  for (const entry of entries) {
    if (code?.[1] && Number(code[1]) !== entry.season_number) continue;
    const byNumber = Boolean(code && entry.episode_number === Number(code[2]));
    const byDate = Boolean(searchText && entry.air_date?.toLowerCase().includes(term));
    const byTitle = Boolean(searchText && entry.title?.toLowerCase().includes(term));
    if (byNumber) exact.push(entry);
    else if (byDate || byTitle) matches.push(entry);
  }
  return exact.concat(matches);
}

export const SeasonsEditor = memo(function SeasonsEditor({
  libraryId,
  seriesId,
  seasonParam,
  onSeasonChange,
  seriesImagesLocked,
  initialEpisodeId,
  onInitialEpisodeDone,
  canEditImages,
}: {
  libraryId?: number;
  seriesId: string;
  seasonParam: string | null;
  onSeasonChange: (n: number) => void;
  seriesImagesLocked: boolean;
  initialEpisodeId?: string;
  onInitialEpisodeDone?: () => void;
  canEditImages: boolean;
}) {
  const t = useT();
  const { data, isLoading, isError, isFetching, refetch } = useCatalogSeriesSeasons(
    seriesId,
    libraryId,
  );
  const queryClient = useQueryClient();
  // Hovering a season loads it, so choosing it shows its editor at once.
  const prefetchSeason = (s: { content_id: string; season_number: number }) => {
    void prefetchCatalogItemDetail(queryClient, s.content_id, libraryId);
    void queryClient.prefetchQuery({
      queryKey: catalogKeys.seasonEpisodes(seriesId, s.season_number, libraryId),
      queryFn: ({ signal }) =>
        fetchCatalogSeasonEpisodes(seriesId, s.season_number, libraryId, { signal }),
    });
  };
  const seasons = data?.seasons ?? [];
  const selectedNum =
    seasonParam !== null && seasons.some((s) => s.season_number === Number(seasonParam))
      ? Number(seasonParam)
      : (seasons.find((s) => s.season_number > 0) ?? seasons[0])?.season_number;

  if (isLoading && !data) return <SeasonSkeleton withStrip />;
  if (isError && seasons.length === 0) {
    return (
      <div
        role="alert"
        className="flex flex-col items-center justify-center gap-3 rounded-xl border p-8 text-center"
      >
        <p className="text-muted-foreground text-sm">{t("web.admin.metadata.loadFailed")}</p>
        <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>
          {t("web.admin.metadata.retry")}
        </Button>
      </div>
    );
  }
  if (seasons.length === 0)
    return <p className="text-muted-foreground text-sm">{t("web.admin.metadata.noSeasons")}</p>;

  return (
    <div className="@container/seasons space-y-5">
      {isError && <RefreshErrorNotice isFetching={isFetching} onRetry={() => void refetch()} />}
      <div className="-mx-1.5 flex gap-3 overflow-x-auto px-1.5 pt-1.5 pb-2">
        {seasons.map((s) => {
          const active = s.season_number === selectedNum;
          return (
            <button
              key={s.content_id}
              type="button"
              onClick={() => onSeasonChange(s.season_number)}
              onPointerEnter={() => prefetchSeason(s)}
              onFocus={() => prefetchSeason(s)}
              aria-pressed={active}
              className="group w-24 shrink-0 text-start sm:w-28"
            >
              <div
                className={cn(
                  "bg-muted aspect-[2/3] overflow-hidden rounded-lg ring-2 ring-offset-2 ring-offset-[var(--background)] transition",
                  active ? "ring-foreground" : "group-hover:ring-border ring-transparent",
                )}
              >
                <ArtworkImg src={s.poster_url} className="h-full w-full object-cover" />
              </div>
              <div
                dir="auto"
                className={cn(
                  "bidi-text mt-1.5 truncate text-xs font-medium",
                  active ? "text-foreground" : "text-muted-foreground",
                )}
              >
                {s.title}
              </div>
              <div className="text-muted-foreground text-[0.6875rem]">
                {t("web.admin.metadata.episodeCount", { count: numberText(s.episode_count) })}
              </div>
            </button>
          );
        })}
      </div>

      {seasons
        .filter((s) => s.season_number === selectedNum)
        .map((s) => (
          <SeasonBlock
            libraryId={libraryId}
            key={s.content_id}
            seriesId={seriesId}
            contentId={s.content_id}
            seasonNum={s.season_number}
            seriesImagesLocked={seriesImagesLocked}
            initialEpisodeId={initialEpisodeId}
            onInitialEpisodeDone={onInitialEpisodeDone}
            canEditImages={canEditImages}
          />
        ))}
    </div>
  );
});

// A season's summary and its episodes. The season's own editor opens in a
// dialog, as an episode's does, so the episodes stay in view.
function SeasonBlock({
  libraryId,
  seriesId,
  contentId,
  seasonNum,
  seriesImagesLocked,
  initialEpisodeId,
  onInitialEpisodeDone,
  canEditImages,
}: {
  libraryId?: number;
  seriesId: string;
  contentId: string;
  seasonNum: number;
  seriesImagesLocked: boolean;
  initialEpisodeId?: string;
  onInitialEpisodeDone?: () => void;
  canEditImages: boolean;
}) {
  const t = useT();
  const {
    data: season,
    isLoading: seasonLoading,
    isError: seasonError,
    isFetching: seasonFetching,
    refetch: refetchSeason,
  } = useCatalogItemDetail(contentId, libraryId);
  const episodes = useCatalogSeasonEpisodes(seriesId, seasonNum, libraryId);
  const expandedEpisodes = useMemo(
    () => (episodes.data ? expandEpisodeEntries(episodes.data.episodes) : undefined),
    [episodes.data],
  );
  // The season's editor; Change artwork opens it on its Images section.
  const [editing, setEditing] = useState<{ request?: SectionRequest } | null>(null);
  if (seasonLoading && !season) return <SeasonSkeleton />;
  if (!season) {
    return (
      <div
        role="alert"
        className="flex flex-col items-center justify-center gap-3 rounded-xl border p-8 text-center"
      >
        <p className="text-muted-foreground text-sm">{t("web.admin.metadata.loadFailed")}</p>
        <Button
          size="sm"
          variant="outline"
          disabled={seasonFetching}
          onClick={() => void refetchSeason()}
        >
          {t("web.admin.metadata.retry")}
        </Button>
      </div>
    );
  }
  const locked = season.locked_fields?.length ?? 0;
  const episodeCount = expandedEpisodes?.length;
  return (
    <div className={cn("space-y-4", FADE_IN)}>
      {seasonError && (
        <RefreshErrorNotice isFetching={seasonFetching} onRetry={() => void refetchSeason()} />
      )}
      <section className="bg-muted/20 border-border/60 flex flex-col gap-3 rounded-xl border px-4 py-3 @xl/seasons:flex-row @xl/seasons:items-center @xl/seasons:justify-between">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
            <h3 dir="auto" className="bidi-text text-base font-semibold">
              {season.title}
            </h3>
            <div className="text-muted-foreground flex flex-wrap items-center gap-x-1.5 text-xs">
              {season.air_date ? <span>{formatDate(season.air_date, "medium")}</span> : null}
              {episodeCount !== undefined ? (
                <>
                  {season.air_date ? <span aria-hidden>{SEPARATOR}</span> : null}
                  <span>
                    {t("web.admin.metadata.episodeCount", {
                      count: numberText(episodeCount),
                    })}
                  </span>
                </>
              ) : null}
              {locked > 0 && (
                <>
                  {season.air_date || episodeCount !== undefined ? (
                    <span aria-hidden>{SEPARATOR}</span>
                  ) : null}
                  <span className="inline-flex items-center gap-1 font-medium text-amber-800 dark:text-amber-300">
                    <Lock className="size-3" aria-hidden />
                    {t("web.admin.metadata.lockedFields", { count: numberText(locked) })}
                  </span>
                </>
              )}
            </div>
          </div>
          {season.overview ? (
            <ClampedBidiParagraph
              text={season.overview}
              className="text-muted-foreground mt-1.5 max-w-prose text-sm"
            />
          ) : null}
        </div>
        <div className="flex shrink-0 flex-wrap gap-2">
          <Button size="sm" variant="outline" onClick={() => setEditing({})}>
            {t("web.admin.metadata.editSeason")}
          </Button>
          {canEditImages && (
            <Button
              size="sm"
              variant="outline"
              onClick={() => setEditing({ request: { section: "images" } })}
            >
              <ImageIcon className="me-1 size-3.5" aria-hidden />
              {t("web.admin.metadata.changeArtwork")}
            </Button>
          )}
        </div>
      </section>
      {editing && (
        <EditMetadataDialog
          item={season}
          libraryId={libraryId}
          open
          onOpenChange={(open) => {
            if (open) return;
            setEditing(null);
          }}
          sectionRequest={editing.request}
          banner={
            seasonError ? (
              <RefreshErrorNotice
                isFetching={seasonFetching}
                onRetry={() => void refetchSeason()}
              />
            ) : undefined
          }
        />
      )}
      <EpisodeList
        libraryId={libraryId}
        seriesId={seriesId}
        seasonNum={seasonNum}
        entries={expandedEpisodes}
        seriesImagesLocked={seriesImagesLocked}
        initialEpisodeId={initialEpisodeId}
        onInitialEpisodeDone={onInitialEpisodeDone}
        canEditImages={canEditImages}
      />
    </div>
  );
}

function SeasonSkeleton({ withStrip = false }: { withStrip?: boolean }) {
  return (
    <div className="space-y-5" aria-busy>
      {withStrip && (
        <div className="flex gap-3 pt-1.5">
          {Array.from({ length: 3 }, (_, i) => (
            <Skeleton key={i} className="aspect-[2/3] w-24 rounded-lg" />
          ))}
        </div>
      )}
      <Skeleton className="h-[140px] w-full rounded-xl sm:h-[156px]" />
      {Array.from({ length: 3 }, (_, i) => (
        <Skeleton key={i} className="h-[110px] w-full rounded-xl" />
      ))}
    </div>
  );
}

function EpisodeList({
  libraryId,
  seriesId,
  seasonNum,
  entries,
  seriesImagesLocked,
  initialEpisodeId,
  onInitialEpisodeDone,
  canEditImages,
}: {
  libraryId?: number;
  seriesId: string;
  seasonNum: number;
  entries?: EpisodeRowEntry[];
  seriesImagesLocked: boolean;
  /** Opens this episode's editor on mount, for Edit Metadata on its page. */
  initialEpisodeId?: string;
  onInitialEpisodeDone?: () => void;
  canEditImages: boolean;
}) {
  const t = useT();
  const queryClient = useQueryClient();
  const { data, isLoading, isError, isFetching, refetch } = useCatalogSeasonEpisodes(
    seriesId,
    seasonNum,
    libraryId,
  );
  // The episode being edited, in a dialog so the list doesn't shift. Episodes
  // opened once show their still lock; only they load their detail.
  const [editing, setEditing] = useState<{ id: string; request?: SectionRequest } | null>(
    initialEpisodeId ? { id: initialEpisodeId } : null,
  );
  const [opened, setOpened] = useState<string[]>(initialEpisodeId ? [initialEpisodeId] : []);
  // Keep the initial episode's page after closing its editor clears initialEpisodeId.
  const [initialTargetId] = useState(initialEpisodeId);
  const [browsePage, setBrowsePage] = useState<number | null>(null);
  const [searchPage, setSearchPage] = useState(0);
  const [query, setQuery] = useState("");
  const deferredQuery = useDeferredValue(query);
  const trimmedQuery = deferredQuery.trim();
  const hasQuery = query.trim().length > 0;
  const headerRef = useRef<HTMLDivElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const searchInputRef = useRef<HTMLInputElement>(null);

  const allEntries = useMemo(
    () => entries ?? (data ? expandEpisodeEntries(data.episodes) : EMPTY_ENTRIES),
    [data, entries],
  );
  const isPaged = allEntries.length > EPISODES_PER_PAGE;
  const filteredEpisodes = useMemo<EpisodeRowEntry[]>(() => {
    if (!isPaged || !trimmedQuery) return allEntries;
    return filterEpisodeEntries(allEntries, trimmedQuery);
  }, [allEntries, isPaged, trimmedQuery]);
  const initialPage = useMemo(() => {
    if (!initialTargetId) return 0;
    const index = allEntries.findIndex((entry) => entry.content_id === initialTargetId);
    return index >= 0 ? Math.floor(index / EPISODES_PER_PAGE) : 0;
  }, [allEntries, initialTargetId]);
  const pageCount = Math.max(1, Math.ceil(filteredEpisodes.length / EPISODES_PER_PAGE));
  const activePage = Math.min(
    Math.max(hasQuery ? searchPage : (browsePage ?? initialPage), 0),
    pageCount - 1,
  );
  const start = isPaged ? activePage * EPISODES_PER_PAGE : 0;
  const visibleEpisodes = isPaged
    ? filteredEpisodes.slice(start, start + EPISODES_PER_PAGE)
    : allEntries;

  const handlePageChange = (next: number, fromFooter = false) => {
    const clamped = Math.min(Math.max(next, 0), pageCount - 1);
    if (hasQuery) setSearchPage(clamped);
    else setBrowsePage(clamped);
    if (fromFooter) {
      headerRef.current?.scrollIntoView?.({ block: "start" });
      headingRef.current?.focus?.({ preventScroll: true });
    }
  };
  const edit = (id: string, section?: Section) => {
    setEditing({ id, request: section ? { section } : undefined });
    if (!opened.includes(id)) setOpened([...opened, id]);
  };
  // Hovering a row loads the episode, so its editor opens without a wait.
  const prefetch = (id: string) => void prefetchCatalogItemDetail(queryClient, id, libraryId);

  return (
    <section className="space-y-2">
      <div
        ref={headerRef}
        className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between"
      >
        <h3
          ref={headingRef}
          tabIndex={-1}
          className="text-muted-foreground focus-visible:ring-ring/50 w-fit rounded-xs px-1 text-xs font-semibold tracking-wide uppercase outline-none focus-visible:ring-[3px]"
        >
          {t("web.admin.metadata.episodes")}
        </h3>
        {isPaged && (
          <div className="relative w-full sm:w-64">
            <Search
              className="text-muted-foreground pointer-events-none absolute start-2.5 top-1/2 size-3.5 -translate-y-1/2"
              aria-hidden="true"
            />
            <Input
              ref={searchInputRef}
              type="search"
              value={query}
              onChange={(event) => {
                setQuery(event.target.value);
                setSearchPage(0);
              }}
              placeholder={t("web.search.placeholder")}
              aria-label={t("web.search.label")}
              className={cn(
                "h-8 ps-8 text-sm [&::-webkit-search-cancel-button]:hidden",
                query && "pe-8",
              )}
            />
            {query && (
              <Button
                type="button"
                variant="ghost"
                size="icon-sm"
                aria-label={t("web.search.clear")}
                onClick={() => {
                  setQuery("");
                  setSearchPage(0);
                  searchInputRef.current?.focus();
                }}
                className="text-muted-foreground hover:text-foreground absolute end-0.5 top-1/2 size-7 -translate-y-1/2"
              >
                <X className="size-3.5" aria-hidden="true" />
              </Button>
            )}
          </div>
        )}
      </div>
      {isError && data && (
        <RefreshErrorNotice isFetching={isFetching} onRetry={() => void refetch()} />
      )}
      {isLoading && !data ? (
        <div className="space-y-2" aria-busy>
          {Array.from({ length: 3 }, (_, i) => (
            <Skeleton key={i} className="h-[110px] w-full rounded-xl" />
          ))}
        </div>
      ) : isError && !data ? (
        <div
          role="alert"
          className="flex flex-col items-center justify-center gap-3 rounded-xl border p-6 text-center"
        >
          <p className="text-muted-foreground text-sm">{t("web.admin.metadata.loadFailed")}</p>
          <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>
            {t("web.admin.metadata.retry")}
          </Button>
        </div>
      ) : (
        <>
          {isPaged && filteredEpisodes.length > 0 && (
            <TablePagination
              page={activePage}
              pageSize={EPISODES_PER_PAGE}
              total={filteredEpisodes.length}
              onPageChange={(next) => handlePageChange(next, false)}
              isFetching={isFetching}
              className="px-1"
            />
          )}
          {isPaged && trimmedQuery && visibleEpisodes.length === 0 ? (
            <p
              role="status"
              className="text-muted-foreground rounded-xl border p-6 text-center text-sm"
            >
              {t("web.search.noMatches")}
            </p>
          ) : (
            <ul className="space-y-2">
              {visibleEpisodes.map((ep, index) => (
                <li
                  key={ep.content_id}
                  aria-posinset={isPaged ? start + index + 1 : undefined}
                  aria-setsize={isPaged ? filteredEpisodes.length : undefined}
                  onPointerEnter={() => prefetch(ep.content_id)}
                  onFocus={() => prefetch(ep.content_id)}
                  className="bg-muted/20 border-border/60 overflow-hidden rounded-xl border"
                >
                  <div className="flex flex-col gap-3 p-3 @lg/seasons:flex-row @lg/seasons:items-start @lg/seasons:gap-4">
                    <div className="bg-muted relative aspect-video w-full shrink-0 overflow-hidden rounded-md @lg/seasons:w-48 @3xl/seasons:w-56">
                      {ep.is_spanned ? (
                        <SpannedEpisodeStill libraryId={libraryId} contentId={ep.content_id} />
                      ) : (
                        <ArtworkImg src={ep.still_url} className="h-full w-full object-cover" />
                      )}
                      {opened.includes(ep.content_id) && (
                        <EpisodeStillLock
                          libraryId={libraryId}
                          contentId={ep.content_id}
                          seriesImagesLocked={seriesImagesLocked}
                        />
                      )}
                    </div>
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap gap-x-1.5 text-sm font-medium">
                        <span className="text-muted-foreground tabular-nums">
                          {t("web.admin.metadata.episodeNumber", {
                            number: numberText(ep.episode_number),
                          })}
                        </span>
                        <span aria-hidden>{SEPARATOR}</span>
                        <span dir="auto" className="bidi-text">
                          {episodeOwnTitle(ep.episode_number, ep.title) ||
                            t("web.admin.metadata.episodeFallback", {
                              number: numberText(ep.episode_number),
                            })}
                        </span>
                      </div>
                      {ep.overview ? (
                        <ClampedBidiParagraph
                          text={ep.overview}
                          className="text-muted-foreground mt-1 text-sm"
                        />
                      ) : (
                        <p className="text-muted-foreground mt-1 line-clamp-2 text-sm">
                          {t("web.admin.metadata.noOverview")}
                        </p>
                      )}
                      <div className="mt-2.5 flex flex-wrap items-center gap-2">
                        <Button size="sm" variant="outline" onClick={() => edit(ep.content_id)}>
                          {t("web.admin.metadata.editEpisode")}
                        </Button>
                        {canEditImages && (
                          <Button
                            size="sm"
                            variant="outline"
                            onClick={() => edit(ep.content_id, "images")}
                          >
                            <ImageIcon className="me-1 size-3.5" aria-hidden />
                            {t("web.admin.metadata.changeStill")}
                          </Button>
                        )}
                      </div>
                    </div>
                  </div>
                </li>
              ))}
            </ul>
          )}
          {isPaged && pageCount > 1 && (
            <div className="border-border/60 flex flex-wrap items-center justify-between gap-2 border-t pt-3">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={activePage === 0}
                onClick={() => handlePageChange(activePage - 1, true)}
              >
                <ChevronLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
                <span>{t("web.ui.pagination.previous")}</span>
              </Button>
              <span className="text-muted-foreground text-xs tabular-nums">
                {t("web.ui.pagination.compact", {
                  page: activePage + 1,
                  pages: pageCount,
                })}
              </span>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={activePage >= pageCount - 1}
                onClick={() => handlePageChange(activePage + 1, true)}
              >
                <span>{t("web.ui.pagination.next")}</span>
                <ChevronRight className="size-4 rtl:rotate-180" aria-hidden="true" />
              </Button>
            </div>
          )}
        </>
      )}
      {editing && (
        <EpisodeEditDialog
          libraryId={libraryId}
          key={editing.id}
          contentId={editing.id}
          sectionRequest={editing.request}
          onClose={() => {
            if (editing.id === initialEpisodeId) onInitialEpisodeDone?.();
            setEditing(null);
          }}
        />
      )}
    </section>
  );
}

// The episode editor, the item page's Edit Metadata dialog. It opens once the
// episode has loaded, which a hover on its row usually did already.
function EpisodeEditDialog({
  libraryId,
  contentId,
  sectionRequest,
  onClose,
}: {
  libraryId?: number;
  contentId: string;
  sectionRequest?: SectionRequest;
  onClose: () => void;
}) {
  const t = useT();
  const {
    data: episode,
    isLoading,
    isError,
    isFetching,
    refetch,
  } = useCatalogItemDetail(contentId, libraryId);
  if (episode) {
    return (
      <EditMetadataDialog
        item={episode}
        libraryId={libraryId}
        open
        onOpenChange={(open) => !open && onClose()}
        sectionRequest={sectionRequest}
        banner={
          isError ? (
            <RefreshErrorNotice isFetching={isFetching} onRetry={() => void refetch()} />
          ) : undefined
        }
      />
    );
  }
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("web.admin.metadata.editEpisode")}</DialogTitle>
          <DialogDescription className="sr-only">
            {isError ? t("web.admin.metadata.loadFailed") : t("web.admin.metadata.loading")}
          </DialogDescription>
        </DialogHeader>
        {isLoading && !isError ? (
          <div className="text-muted-foreground flex items-center justify-center gap-2 py-8 text-sm">
            <Loader2 className="size-4 animate-spin" aria-hidden />
            <span>{t("web.admin.metadata.loading")}</span>
          </div>
        ) : (
          <div role="alert" className="space-y-4 py-2">
            <p className="text-muted-foreground text-sm">{t("web.admin.metadata.loadFailed")}</p>
            <DialogFooter>
              <Button variant="outline" size="sm" onClick={onClose}>
                {t("web.ui.close")}
              </Button>
              <Button size="sm" disabled={isFetching} onClick={() => void refetch()}>
                {t("web.admin.metadata.retry")}
              </Button>
            </DialogFooter>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}

// Shows a spanned episode's own still once its detail is already cached (from
// hover/focus prefetch or opening its editor), without triggering unbounded
// per-row fetches or copying the first episode's still.
function SpannedEpisodeStill({ libraryId, contentId }: { libraryId?: number; contentId: string }) {
  const { data: episode } = useQuery<ItemDetail>({
    queryKey: catalogKeys.itemDetail(contentId, libraryId),
    queryFn: ({ signal }) => fetchCatalogItemDetail(contentId, libraryId, { signal }),
    enabled: false,
  });
  const stillUrl =
    episode && episode.poster_is_episode_still !== false ? episode.poster_url : undefined;
  return <ArtworkImg src={stillUrl} className="h-full w-full object-cover" />;
}

// The still's own lock, on the episode row. A series' "Lock all artwork"
// covers it too; that lock is changed on the Artwork tab.
function EpisodeStillLock({
  libraryId,
  contentId,
  seriesImagesLocked,
}: {
  libraryId?: number;
  contentId: string;
  seriesImagesLocked: boolean;
}) {
  const t = useT();
  const {
    data: episode,
    isError,
    isFetching,
    refetch,
  } = useCatalogItemDetail(contentId, libraryId);
  if (!episode && !isError) return null;
  const episodeImagesLocked = episode?.locked_fields?.includes(FIELD_IMAGES) ?? false;
  return (
    <div className="absolute end-1.5 top-1.5 flex items-center gap-1">
      {isError && (
        <span role="alert" className="inline-flex">
          <button
            type="button"
            disabled={isFetching}
            title={t("web.admin.metadata.loadFailed")}
            onClick={() => void refetch()}
            className="bg-destructive-fill text-destructive-foreground focus-visible:ring-ring/50 inline-flex min-h-6 items-center gap-1 rounded-md px-1.5 text-[0.625rem] font-medium outline-none focus-visible:ring-[3px] disabled:opacity-50"
          >
            <RotateCw className={cn("size-3", isFetching && "animate-spin")} aria-hidden />
            {t("web.admin.metadata.retry")}
          </button>
        </span>
      )}
      {episode && (
        <SlotLockToggle
          owner={episode}
          field={FIELD_STILL}
          inheritedLock={seriesImagesLocked || episodeImagesLocked}
          label={t("web.admin.metadata.lock.still")}
          lockedHint={t("web.admin.metadata.lock.stillLockedHint")}
          unlockedHint={t("web.admin.metadata.lock.stillUnlockedHint")}
          className="bg-black/75 backdrop-blur-sm"
          stateClassName={(locked) =>
            locked ? "text-amber-300 hover:text-amber-200" : "text-white/85 hover:text-white"
          }
        />
      )}
    </div>
  );
}
