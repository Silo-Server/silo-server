import { useCallback, useMemo, useState, type ReactNode } from "react";
import { Check, ChevronLeft, ChevronRight } from "lucide-react";
import type { Season } from "@/api/types";
import { usePrefetchCatalogSeason, type UnavailableSeason } from "@/hooks/queries/catalogRead";
import { useRefusedSeasons } from "@/hooks/queries/useRequests";
import { useCarouselEmbla } from "@/hooks/useCarouselEmbla";
import { buildItemHref } from "@/lib/mediaNavigation";
import { formatSeasonMeta, formatSeasonProgress, getSeasonDisplayTitle } from "./itemDetailLayout";
import CardPlayOverlay from "@/components/CardPlayOverlay";
import CardOverlays from "@/components/overlays/CardOverlays";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { useAppLanguage, useT } from "@/i18n";
import { overlayDataFromSeason } from "@/lib/overlays";
import WatchProgressBar from "@/components/WatchProgressBar";
import { buildSeasonPickerEntries } from "@/lib/upcomingSeasons";
import { useFoldedRuns } from "./useFoldedRuns";
import {
  MissingSeasonFoldSlide,
  MissingSeasonRunSlide,
  UnavailableSeasonSlide,
} from "./components/UnavailableSeasonCards";
import { SeasonRowViewport } from "./seasonRowViewport";

interface SeasonCarouselProps {
  /** The series, whose missing seasons can be requested from the row. */
  seriesId?: string;
  seasons: Season[];
  /** False when the library's seasons could not be read: the row then states no total. */
  seasonsKnown?: boolean;
  /** The series page's library scope, kept on each season link. */
  libraryId?: number;
  /** Seasons the library has none of, shown among the others; consecutive missing ones fold. */
  unavailable?: UnavailableSeason[];
  /** Stands in for an unavailable season's missing poster. */
  seriesPosterUrl?: string;
}

const NO_UNAVAILABLE: UnavailableSeason[] = [];

export default function SeasonCarousel({
  seriesId,
  seasons,
  seasonsKnown = true,
  libraryId,
  unavailable = NO_UNAVAILABLE,
  seriesPosterUrl,
}: SeasonCarouselProps) {
  useAppLanguage();
  const t = useT();
  const prefetchSeason = usePrefetchCatalogSeason(libraryId);
  const { prefs: overlayPrefs } = useOverlayPrefs();
  // Runs of missing seasons, keyed by their first season; another series folds them all.
  const { isUnfolded, setFolded, refocus } = useFoldedRuns(seriesId);
  // Held here, not per card: folding a run unmounts its cards, and a refused
  // season must stay unoffered when the run unfolds again.
  const refusedSeasons = useRefusedSeasons();
  const entries = useMemo(
    () => buildSeasonPickerEntries(seasons, unavailable),
    [seasons, unavailable],
  );

  if (entries.length === 0) {
    return null;
  }

  const unavailableSlide = (season: UnavailableSeason) => (
    <li key={season.content_id} className="embla__slide shrink-0">
      <UnavailableSeasonSlide
        season={season}
        seriesId={seriesId}
        libraryId={libraryId}
        seriesPosterUrl={seriesPosterUrl}
        refusedSeasons={refusedSeasons}
        href={buildItemHref({ contentId: season.content_id, libraryId })}
        onPrefetch={() => prefetchSeason(season.content_id)}
      />
    </li>
  );

  return (
    // Only the seasons the library has count; missing and upcoming ones don't.
    <SeasonRail count={seasonsKnown ? seasons.length : undefined}>
      {entries.map((entry) => {
        if (entry.kind === "unavailable") return unavailableSlide(entry.season);
        if (entry.kind === "missingRun") {
          const [first] = entry.seasons;
          const last = entry.seasons[entry.seasons.length - 1] ?? first;
          const key = `run:${first.content_id}`;
          if (!isUnfolded(key)) {
            return (
              <li key={key} className="embla__slide shrink-0">
                <MissingSeasonRunSlide
                  seasons={entry.seasons}
                  seriesPosterUrl={seriesPosterUrl}
                  focusOnMount={refocus === key}
                  onExpand={() => setFolded(key, true)}
                />
              </li>
            );
          }
          const fold = (end: string) => (
            <li key={`${key}:${end}`} className="embla__slide shrink-0">
              <MissingSeasonFoldSlide
                first={first.season_number}
                last={last.season_number}
                focusOnMount={refocus === `${key}:${end}`}
                onFold={() => setFolded(key, false)}
              />
            </li>
          );
          return [fold("start"), ...entry.seasons.map(unavailableSlide), fold("end")];
        }
        const season = entry.season;
        const userData = season.user_data;
        const isCompleted = userData?.played === true;
        const hasProgress =
          !isCompleted &&
          userData != null &&
          (userData.watched_count > 0 || userData.in_progress_count > 0);
        const progressPercent =
          hasProgress && season.episode_count > 0
            ? Math.round((userData.watched_count / season.episode_count) * 100)
            : 0;
        const seasonHref = buildItemHref({ contentId: season.content_id, libraryId });

        return (
          <li key={season.content_id} className="embla__slide shrink-0">
            <div className="group/season w-[160px] sm:w-[170px]">
              {/* Poster */}
              <div className="group/media relative">
                <ViewTransitionLink
                  to={seasonHref}
                  prefetchOn="intent"
                  onPrefetch={() => prefetchSeason(season.content_id)}
                  itemType="season"
                  className="media-card-image relative block aspect-[2/3] overflow-hidden rounded-xl"
                >
                  {season.poster_url ? (
                    <img
                      src={season.poster_url}
                      alt={getSeasonDisplayTitle(season)}
                      className="h-full w-full object-cover transition-transform duration-300 group-hover/season:scale-105"
                      loading="lazy"
                      decoding="async"
                    />
                  ) : (
                    <div className="text-muted-foreground bg-surface flex h-full items-center justify-center p-4 text-center text-sm font-medium">
                      {getSeasonDisplayTitle(season)}
                    </div>
                  )}

                  {overlayPrefs && (
                    <CardOverlays
                      data={overlayDataFromSeason(season)}
                      prefs={overlayPrefs}
                      hasProgressBar={isCompleted || hasProgress}
                    />
                  )}

                  {/* Completed checkmark: black, like CardWatchStatus; white on this green is under 3:1 */}
                  {isCompleted && (
                    <div
                      role="img"
                      aria-label={t("web.common.overlays.watched")}
                      // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
                      className="absolute top-2.5 right-2.5 z-20 rounded-full bg-green-500/90 p-1 text-black shadow-sm"
                    >
                      <Check aria-hidden="true" className="size-3.5" strokeWidth={3} />
                    </div>
                  )}

                  {(isCompleted || hasProgress) && (
                    <WatchProgressBar
                      percent={isCompleted ? 100 : progressPercent}
                      fillColor={isCompleted ? "#4caf50" : undefined}
                      animate
                    />
                  )}
                </ViewTransitionLink>
                {season.play_content_id ? (
                  <CardPlayOverlay
                    contentId={season.play_content_id}
                    title={getSeasonDisplayTitle(season)}
                    type="episode"
                  />
                ) : null}
              </div>

              {/* Info — always the same height */}
              <ViewTransitionLink
                to={seasonHref}
                onPrefetch={() => prefetchSeason(season.content_id)}
                itemType="season"
                className="block px-0.5 pt-2.5"
              >
                <div dir="auto" className="bidi-text truncate text-[0.8125rem] font-semibold">
                  {getSeasonDisplayTitle(season)}
                </div>
                <div className="text-muted-foreground text-xs">
                  {hasProgress
                    ? formatSeasonProgress(season, userData.watched_count)
                    : formatSeasonMeta(season)}
                </div>
              </ViewTransitionLink>
            </div>
          </li>
        );
      })}
    </SeasonRail>
  );
}

/**
 * The drag-scrollable season row with hover arrows. Children are the season
 * slides, each an `<li className="embla__slide shrink-0">`.
 */
/** count is the row's season total; leave it out when it is not known. */
export function SeasonRail({ count, children }: { count?: number; children: ReactNode }) {
  const t = useT();
  const { emblaRef, canScrollPrev, canScrollNext, scrollPrev, scrollNext } = useCarouselEmbla();
  // The row clips its cards, so a card that reads ahead watches against it.
  const [viewport, setViewport] = useState<HTMLDivElement | null>(null);
  const viewportRef = useCallback(
    (node: HTMLDivElement | null) => {
      emblaRef(node);
      setViewport(node);
    },
    [emblaRef],
  );

  return (
    <section className="group/carousel">
      <div className="mb-5 flex items-end justify-between gap-4">
        <h2 className="text-xl font-semibold">{t("web.detail.seasons.heading")}</h2>
        {count !== undefined && (
          <span className="text-muted-foreground text-sm">
            {t("web.detail.seasons.totalCount", { count })}
          </span>
        )}
      </div>

      <div className="relative">
        {canScrollPrev && (
          <button
            type="button"
            onClick={scrollPrev}
            className="from-background/90 absolute start-0 top-0 bottom-0 z-10 flex h-11 w-11 items-center justify-center self-center bg-gradient-to-r to-transparent opacity-0 transition-opacity duration-200 group-hover/carousel:opacity-100 focus-visible:opacity-100 rtl:bg-gradient-to-l"
            aria-label={t("web.detail.carousel.scrollLeft")}
          >
            <ChevronLeft className="text-foreground h-6 w-6" />
          </button>
        )}

        <div ref={viewportRef} className="embla__viewport -mt-1 overflow-hidden pt-1 pb-5">
          <ul role="list" className="embla__container flex cursor-grab list-none gap-4">
            <SeasonRowViewport.Provider value={viewport}>{children}</SeasonRowViewport.Provider>
          </ul>
        </div>

        {canScrollNext && (
          <button
            type="button"
            onClick={scrollNext}
            className="from-background/90 absolute end-0 top-0 bottom-0 z-10 flex h-11 w-11 items-center justify-center self-center bg-gradient-to-l to-transparent opacity-0 transition-opacity duration-200 group-hover/carousel:opacity-100 focus-visible:opacity-100 rtl:bg-gradient-to-r"
            aria-label={t("web.detail.carousel.scrollRight")}
          >
            <ChevronRight className="text-foreground h-6 w-6" />
          </button>
        )}
      </div>
    </section>
  );
}
