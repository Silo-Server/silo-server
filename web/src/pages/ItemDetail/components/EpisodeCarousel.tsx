import { type ReactNode, useLayoutEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router";
import { buildItemHref } from "@/lib/mediaNavigation";
import { ChevronLeft, ChevronRight, Ellipsis, RotateCcw } from "lucide-react";
import type { EpisodeListItem, ItemDetail, Season } from "@/api/types";
import { Button } from "@/components/ui/button";
import { useCarouselEmbla } from "@/hooks/useCarouselEmbla";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { useT } from "@/i18n";
import { getSeasonDisplayTitle } from "@/lib/seasonLabels";
import { useUnavailableEpisodeCards } from "../useUnavailableEpisodeCards";
import { useEpisodeTargetLabel } from "../useEpisodeTargetLabel";
import {
  EPISODES_PER_PAGE,
  episodePage,
  rangeLabel,
  rowForEpisode,
  slideEpisode,
  slideKey,
} from "../seriesNavigation";
import {
  episodeLinkLibraryId,
  formatSeasonProgress,
  resolveLeafPrimaryAction,
} from "../itemDetailLayout";
import EpisodeCard from "./EpisodeCard";
import EpisodePicker from "./EpisodePicker";
import SeasonDetails from "../SeasonDetails";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useOnViewTranslation } from "@/hooks/useOnViewTranslation";
import EpisodesTranslationAction from "./EpisodesTranslationAction";
import { EpisodeCarouselSkeleton } from "./SectionSkeletons";

interface Props {
  season: Season;
  episodes: EpisodeListItem[];
  playbackEpisodes: EpisodeListItem[];
  unscopedPending: boolean;
  retryPlayback?: () => void;
  selectedId?: string;
  /**
   * The episode the page above shows. Its card draws this position, the one Play
   * resumes from: the list can be older after the player is minimized, and has
   * no position for the later episodes of a multi-episode video.
   */
  selectedEpisode?: Pick<ItemDetail, "user_data">;
  playId?: string;
  episodeLabels?: string;
  libraryId?: number;
  controls: ReactNode;
  seriesId: string;
  loading: boolean;
  error: boolean;
  retry: () => void;
}

export default function EpisodeCarousel({
  season,
  episodes,
  playbackEpisodes,
  unscopedPending,
  retryPlayback,
  selectedId,
  selectedEpisode,
  playId,
  episodeLabels,
  libraryId,
  controls,
  seriesId,
  loading,
  error,
  retry,
}: Props) {
  const t = useT();
  const navigate = useNavigate();
  // Keep observing the overview after closing it so an accepted translation can finish.
  const [panel, setPanel] = useState<"unopened" | "open" | "closed">("unopened");
  const showSeason = panel === "open";
  const [browse, setBrowse] = useState<{ page: number; index: number } | { key: string }>();
  // Only reset season-specific controls. Keep the pill strip and its focus
  // mounted while the new episode list loads.
  const [previousSeason, setPreviousSeason] = useState(season.content_id);
  if (previousSeason !== season.content_id) {
    setPreviousSeason(season.content_id);
    setPanel("unopened");
    setBrowse(undefined);
  }
  const [previousSelection, setPreviousSelection] = useState(selectedId);
  if (previousSelection !== selectedId) {
    setPreviousSelection(selectedId);
    setBrowse(undefined);
  }
  // One translation job covers the season overview and all its episodes.
  const detail = useCatalogItemDetail(
    panel === "unopened" || previousSeason !== season.content_id ? undefined : season.content_id,
    libraryId,
  );
  const pendingLanguage = episodes.find(
    (e) => e.pending_translation_language,
  )?.pending_translation_language;
  const translation = useOnViewTranslation({
    content_id: season.content_id,
    series_id: seriesId,
    season_number: season.season_number,
    pending_translation_language: pendingLanguage ?? detail.data?.pending_translation_language,
  });
  const extra = useUnavailableEpisodeCards(
    { ...season, series_id: seriesId },
    episodes,
    loading || error,
    libraryId,
    episodeLabels,
    (key) => setBrowse({ key }),
  );
  // Keep the playable list separate for search, resume, and playback.
  const slides = extra.length
    ? [...episodes, ...extra].sort(
        (a, b) => slideEpisode(a).episode_number - slideEpisode(b).episode_number,
      )
    : episodes;
  const target = rowForEpisode(episodes, playId);
  const targetLabel = useEpisodeTargetLabel(target, playId, episodeLabels, libraryId);
  const currentId = selectedId ?? target?.content_id;
  const wide = useMediaQuery("(min-width: 48rem)");
  const lastPage = Math.max(0, Math.ceil(slides.length / EPISODES_PER_PAGE) - 1);
  const cardIndex =
    browse && "key" in browse ? slides.findIndex((slide) => slideKey(slide) === browse.key) : -1;
  const position = browse && "page" in browse ? browse : undefined;
  const page = Math.min(
    lastPage,
    cardIndex >= 0
      ? Math.floor(cardIndex / EPISODES_PER_PAGE)
      : (position?.page ?? episodePage(slides, currentId)),
  );
  const start = page * EPISODES_PER_PAGE;
  const visible = slides.slice(start, start + EPISODES_PER_PAGE);
  const selected = rowForEpisode(visible, currentId);
  const { prefs, quickActionMode } = useOverlayPrefs();
  const spoilers = useEpisodeSpoilerPrefs();
  const playback = useMemo(
    () =>
      playbackEpisodes === episodes
        ? undefined
        : new Map(playbackEpisodes.map((row) => [row.content_id, row])),
    [episodes, playbackEpisodes],
  );
  const long = lastPage > 0;
  const { emblaApi, emblaRef, canScrollPrev, canScrollNext, scrollPrev, scrollNext } =
    useCarouselEmbla({ options: { slidesToScroll: 1 } });
  // Leave some context on desktop, but lead with the selected card on phones.
  const offset = wide ? 1 : 0;
  const initial =
    cardIndex >= 0
      ? cardIndex - start
      : (position?.index ?? (selected ? Math.max(0, visible.indexOf(selected) - offset) : 0));
  // Reposition only on a deliberate selection or range change, never on a
  // watch status refresh or a drag. Embla trims duplicate snaps at the end.
  useLayoutEffect(() => {
    if (!emblaApi) return;
    const align = () => emblaApi.scrollTo(initial, true);
    align();
    // Availability can arrive after the first list. Embla rebuilds its
    // snap points after layout when cards are inserted ahead of the target.
    emblaApi.on("slidesChanged", align);
    return () => {
      emblaApi.off("slidesChanged", align);
    };
  }, [emblaApi, page, initial, browse, selectedId]);
  function go(index: number, end = false) {
    setBrowse({ page: index, index: end ? EPISODES_PER_PAGE - 1 : 0 });
  }
  function reveal(row: EpisodeListItem) {
    const index = slides.indexOf(row);
    setBrowse({
      page: Math.floor(index / EPISODES_PER_PAGE),
      index: Math.max(0, (index % EPISODES_PER_PAGE) - offset),
    });
  }
  function openEpisode(row: EpisodeListItem, id: string) {
    if (selectedId === id) {
      reveal(row);
      return;
    }
    navigate(buildItemHref({ contentId: id, libraryId: episodeLinkLibraryId(row, libraryId) }), {
      replace: true,
      state: {
        preserveScroll: !!selectedId,
        episodeSeriesId: seriesId,
        episodeSeasonNumber: row.season_number,
      },
    });
  }
  function goTarget() {
    if (!target) return;
    if (selectedId) openEpisode(target, playId ?? target.content_id);
    else reveal(target);
  }
  function arrow(prev: boolean) {
    const canMove = prev ? canScrollPrev : canScrollNext;
    const other = page + (prev ? -1 : 1);
    const disabled = !canMove && (other < 0 || other > lastPage);
    const Icon = prev ? ChevronLeft : ChevronRight;
    return (
      <Button
        type="button"
        variant="secondary"
        size="icon"
        className="size-9 rounded-full aria-disabled:opacity-40"
        aria-disabled={disabled}
        aria-label={t(prev ? "web.detail.carousel.scrollLeft" : "web.detail.carousel.scrollRight")}
        onClick={() => {
          if (disabled) return;
          if (canMove) (prev ? scrollPrev : scrollNext)();
          else go(other, prev);
        }}
      >
        <Icon className="size-4 rtl:rotate-180" aria-hidden="true" />
      </Button>
    );
  }
  return (
    <section
      className="page-shell episode-detail-navigation"
      aria-label={t("web.detail.seasons.navigationRegion")}
    >
      <div className="mb-3 flex flex-wrap items-center gap-1.5 sm:gap-3">
        <h2 className="me-1 text-lg font-bold tracking-tight sm:text-xl">
          {t("web.detail.episodes.heading")}
        </h2>
        {controls}
        {long && (
          <EpisodePicker
            key={season.content_id}
            episodes={episodes}
            slides={slides}
            page={page}
            onSelect={openEpisode}
            episodeLabels={episodeLabels}
            targetLabel={targetLabel}
            onTarget={goTarget}
            onPage={go}
          />
        )}
        {pendingLanguage && <EpisodesTranslationAction {...translation} />}
        <div className="ms-auto flex items-center gap-2">
          <span className="text-muted-foreground me-1 hidden text-sm lg:inline">
            {formatSeasonProgress(season, season.user_data?.watched_count ?? 0)}
          </span>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="size-9 rounded-full"
            aria-expanded={showSeason}
            aria-label={[getSeasonDisplayTitle(season), t("web.detail.actions.more")].join(
              t("web.detail.separator.dot"),
            )}
            onClick={() => setPanel(showSeason ? "closed" : "open")}
          >
            <Ellipsis aria-hidden="true" />
          </Button>
          {slides.length > 1 && (
            <div className="hidden gap-2 sm:flex">
              {arrow(true)}
              {arrow(false)}
            </div>
          )}
        </div>
      </div>
      {showSeason && retryPlayback && (
        <div role="alert" className="flex items-center gap-3 text-sm">
          {t("web.detail.page.itemLoadFailed")}
          <Button variant="outline" size="sm" onClick={retryPlayback}>
            {t("common.retry")}
          </Button>
        </div>
      )}
      {showSeason && (
        <SeasonDetails
          query={detail}
          translation={pendingLanguage ? undefined : translation}
          season={season}
          libraryId={libraryId}
          playbackEpisodes={playbackEpisodes}
          unscopedPending={unscopedPending}
        />
      )}
      {error ? (
        <div className="flex items-center gap-3 text-sm" role="alert">
          {t("detail.error.loadEpisodes")}
          <Button variant="outline" onClick={retry}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : loading ? (
        <EpisodeCarouselSkeleton showHeading={false} />
      ) : !visible.length ? (
        <p className="text-muted-foreground py-4 text-sm">{t("web.detail.seasons.noEpisodes")}</p>
      ) : (
        <div
          ref={emblaRef}
          key={`${season.content_id}:${page}`}
          data-nav-group
          className="embla__viewport -mx-1 overflow-hidden px-1 py-1"
        >
          <ul className="embla__container flex cursor-grab list-none gap-4" role="list">
            {visible.map((slide, i) => (
              <li
                key={slideKey(slide)}
                className="embla__slide w-[min(64vw,17rem)] shrink-0 lg:w-[clamp(14rem,20vw,22rem)]"
                data-episode={slideEpisode(slide).episode_number}
                aria-posinset={start + i + 1}
                aria-setsize={slides.length}
              >
                {"node" in slide ? (
                  slide.node
                ) : (
                  <EpisodeCard
                    seriesId={seriesId}
                    episode={slide}
                    playbackEpisode={playback?.get(slide.content_id) ?? slide}
                    current={slide === selected}
                    progress={
                      resolveLeafPrimaryAction((slide === selected && selectedEpisode) || slide)
                        .progress
                    }
                    preserveScroll={!!selectedId}
                    libraryId={libraryId}
                    episodeLabels={episodeLabels}
                    overlayPrefs={prefs}
                    quickActionMode={quickActionMode}
                    spoilerPrefs={spoilers}
                  />
                )}
              </li>
            ))}
          </ul>
        </div>
      )}
      {long && (
        <div className="border-border mt-4 flex flex-wrap items-center justify-between gap-1 border-t pt-2 text-sm">
          <Button
            size="sm"
            variant="ghost"
            className="h-auto max-w-full whitespace-normal"
            disabled={!page}
            aria-label={page > 0 ? undefined : t("web.detail.carousel.scrollLeft")}
            onClick={() => go(page - 1)}
          >
            <ChevronLeft aria-hidden="true" className="rtl:rotate-180" />
            {page > 0 && rangeLabel(slides, page - 1, episodeLabels)}
          </Button>
          {targetLabel && (
            <Button variant="ghost" size="sm" onClick={goTarget}>
              <RotateCcw aria-hidden="true" />
              {targetLabel}
            </Button>
          )}
          <Button
            size="sm"
            variant="ghost"
            className="h-auto max-w-full whitespace-normal"
            disabled={page === lastPage}
            aria-label={page < lastPage ? undefined : t("web.detail.carousel.scrollRight")}
            onClick={() => go(page + 1)}
          >
            {page < lastPage && rangeLabel(slides, page + 1, episodeLabels)}
            <ChevronRight aria-hidden="true" className="rtl:rotate-180" />
          </Button>
        </div>
      )}
    </section>
  );
}
