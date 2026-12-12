import { CalendarClock, ChevronsLeftRight, ChevronsRightLeft, CircleAlert } from "lucide-react";
import { useContext, useState, type ReactNode } from "react";
import { ClampedText } from "@/components/ClampedText";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import type { UnavailableSeason } from "@/hooks/queries/catalogRead";
import { useSeasonRequest, type RefusedSeasons } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useIntersectionObserver } from "@/hooks/useIntersectionObserver";
import { useT } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import { seasonDisplayName } from "../itemDetailLayout";
import { missingRequestState } from "../missingRequestState";
import { SeasonRowViewport } from "../seasonRowViewport";
import { useFocusOnMount } from "../useFoldedRuns";
import { MissingRequestChip, UpcomingHatch } from "./UnavailableEpisodeCards";

/*
 * Season-row cards for seasons the library has none of, drawn like the
 * episode gap cards (UnavailableEpisodeCards):
 *   - missing (an episode aired): amber outline, faded grayscale poster, a
 *     MISSING pill;
 *   - upcoming (nothing aired yet): dashed, hatched, a pill with the first air date;
 *   - a run of consecutive missing seasons folded into one card, and the Fold
 *     cards at both ends of an unfolded run.
 * Every card keeps the size of a season card, so the row's height is unchanged.
 */

const POSTER_FRAME = "media-card-image relative block aspect-[2/3] overflow-hidden rounded-xl";
// group/season takes the season card's width, which detailLayout.css narrows on small screens.
const SLIDE = "group/season w-[160px] sm:w-[170px] select-none";

const MISSING_PILL =
  "inline-flex max-w-[calc(100%-1rem)] items-center gap-1 rounded-full bg-amber-500 px-2.5 py-1 text-[0.6875rem] font-bold tracking-wider whitespace-nowrap text-black uppercase shadow-md";

function seasonName(season: UnavailableSeason): string {
  return seasonDisplayName(season.season_number, season.title);
}

/**
 * The season poster, else the series poster, faded; a blank frame names the
 * season instead, near its top and in at most two lines, so the centred badge
 * leaves it readable. A poster that fails to load gives way to the next one.
 */
function FadedPoster({
  season,
  seriesPosterUrl,
  className,
  blankLabel,
}: {
  season: UnavailableSeason;
  seriesPosterUrl?: string;
  className: string;
  /** What a blank frame names, when it stands for more than `season`. */
  blankLabel?: string;
}) {
  const [failed, setFailed] = useState<ReadonlySet<string>>(() => new Set());
  const url = [season.poster_url, seriesPosterUrl].find((u) => u && !failed.has(u));
  if (!url) {
    return (
      <div className="text-muted-foreground bg-surface flex h-full items-start justify-center p-4 pt-6 text-center text-sm font-medium">
        <ClampedText as="span" text={blankLabel ?? seasonName(season)} className="line-clamp-2" />
      </div>
    );
  }
  return (
    <img
      src={url}
      alt=""
      className={`h-full w-full object-cover ${className}`}
      loading="lazy"
      decoding="async"
      onError={() => setFailed((prev) => new Set(prev).add(url))}
    />
  );
}

/** The caption under a poster, a second way to the season that screen readers and Tab skip. */
function CaptionLink({
  href,
  onPrefetch,
  title,
  children,
  italic = false,
}: {
  href: string;
  onPrefetch: () => Promise<unknown>;
  title: string;
  children: ReactNode;
  italic?: boolean;
}) {
  return (
    <ViewTransitionLink
      to={href}
      onPrefetch={onPrefetch}
      tabIndex={-1}
      aria-hidden
      className="block"
    >
      <div className="px-0.5 pt-2.5">
        <div
          dir="auto"
          className={`bidi-text text-muted-foreground truncate text-[0.8125rem] font-semibold ${italic ? "italic" : ""}`}
        >
          {title}
        </div>
        <div className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-xs">
          {children}
        </div>
      </div>
    </ViewTransitionLink>
  );
}

/** A season the library has none of: missing (an episode aired) or upcoming. */
export function UnavailableSeasonSlide({
  season,
  seriesId,
  libraryId,
  seriesPosterUrl,
  refusedSeasons,
  href,
  onPrefetch,
}: {
  season: UnavailableSeason;
  /** The series a missing season's request names; without it the card offers none. */
  seriesId?: string;
  libraryId?: number;
  seriesPosterUrl?: string;
  /** Refusals that outlive this card, which unmounts when its run folds. */
  refusedSeasons?: RefusedSeasons;
  href: string;
  onPrefetch: () => Promise<unknown>;
}) {
  const t = useT();
  const { profile } = useCurrentProfile();
  const name = seasonName(season);
  const requestable = Boolean(profile?.id) && Boolean(seriesId) && season.state === "missing";
  // An unfolded run can hold many seasons, so a card reads its request state
  // only once it comes within a row's width of the row's visible part, and
  // keeps it after. The row clips its cards, so the card watches against the
  // row itself; outside one, against the browser viewport. Without
  // IntersectionObserver every card reads at once.
  const row = useContext(SeasonRowViewport);
  const [near, setNear] = useState(() => typeof IntersectionObserver === "undefined");
  const nearRef = useIntersectionObserver({
    onIntersect: () => setNear(true),
    enabled: requestable && !near,
    root: row,
    rootMargin: row ? "0px 100%" : "100%",
  });
  // A missing season is requested from its card, as from its page's stack.
  const seasonRequest = useSeasonRequest(
    { content_id: season.content_id, series_id: seriesId, season_number: season.season_number },
    libraryId,
    requestable && near,
    refusedSeasons,
  );
  const request = missingRequestState(seasonRequest, name);
  if (season.state === "upcoming") {
    const date = formatDate(season.first_air_date, "medium");
    return (
      <div className={SLIDE}>
        <ViewTransitionLink
          to={href}
          prefetchOn="intent"
          onPrefetch={onPrefetch}
          aria-label={t("web.detail.seasons.upcomingLabel", { season: name, date })}
          className={`${POSTER_FRAME} border-foreground/30 @container border-2 border-dashed`}
        >
          <FadedPoster
            season={season}
            seriesPosterUrl={seriesPosterUrl}
            className="opacity-25 grayscale"
          />
          <UpcomingHatch />
          <div className="absolute inset-0 flex items-center justify-center px-2">
            <span className="bg-primary text-primary-foreground inline-flex max-w-[calc(100%-0.5rem)] items-center gap-1 rounded-full px-2.5 py-1 text-[0.6875rem] font-semibold whitespace-nowrap shadow-md">
              <CalendarClock className="h-3.5 w-3.5 shrink-0 @max-[8rem]:hidden" aria-hidden />
              <span className="truncate">{date}</span>
            </span>
          </div>
        </ViewTransitionLink>
        <CaptionLink href={href} onPrefetch={onPrefetch} title={name} italic>
          <span className="border-primary/60 text-primary rounded-sm border px-1.5 py-px text-[0.625rem] font-bold tracking-wider uppercase">
            {t("web.detail.seasons.upcomingTag")}
          </span>
        </CaptionLink>
      </div>
    );
  }
  const aired = t("web.detail.seasons.missingMeta", { count: season.aired_episode_count });
  return (
    <div ref={nearRef} className={SLIDE}>
      {/* The chip sits beside the poster link, not in it: a link can't hold a button. */}
      <div className="relative">
        <ViewTransitionLink
          to={href}
          prefetchOn="intent"
          onPrefetch={onPrefetch}
          aria-label={t("web.detail.seasons.missingLabel", {
            season: name,
            count: season.aired_episode_count,
          })}
          className={`${POSTER_FRAME} border-2 border-amber-500/60 transition-colors hover:border-amber-500`}
        >
          <FadedPoster
            season={season}
            seriesPosterUrl={seriesPosterUrl}
            className="opacity-40 grayscale"
          />
          <div className="absolute inset-0 flex items-center justify-center">
            <span className={MISSING_PILL}>
              <CircleAlert className="h-3.5 w-3.5 shrink-0" aria-hidden />
              <span className="truncate">{t("web.detail.seasons.missingTag")}</span>
            </span>
          </div>
        </ViewTransitionLink>
        <MissingRequestChip request={request} />
      </div>
      <CaptionLink href={href} onPrefetch={onPrefetch} title={name}>
        <span className="truncate">{aired}</span>
      </CaptionLink>
    </div>
  );
}

/**
 * Consecutive missing seasons folded into one card, so a long-running show
 * the library holds one season of does not fill the row with gaps. Selecting
 * it unfolds the seasons in place.
 */
export function MissingSeasonRunSlide({
  seasons,
  seriesPosterUrl,
  focusOnMount = false,
  onExpand,
}: {
  seasons: [UnavailableSeason, ...UnavailableSeason[]];
  seriesPosterUrl?: string;
  /** Take focus when it appears, after a Fold card folded the run back into it. */
  focusOnMount?: boolean;
  onExpand: () => void;
}) {
  const t = useT();
  const ref = useFocusOnMount<HTMLButtonElement>(focusOnMount);
  const first = seasons[0];
  const last = seasons[seasons.length - 1] ?? first;
  const range = { first: first.season_number, last: last.season_number };
  return (
    <button
      ref={ref}
      type="button"
      onClick={onExpand}
      aria-label={t("web.detail.seasons.missingRunLabel", { ...range, count: seasons.length })}
      className={`group block cursor-pointer text-start focus-visible:outline-none ${SLIDE}`}
    >
      <div className="group-focus-visible:ring-ring relative aspect-[2/3] rounded-xl group-focus-visible:ring-2">
        {/* Two cards behind the front one, each narrower and lower, so only
            their rounded bottoms show, like a stack of notifications. */}
        <div
          aria-hidden
          className="absolute inset-x-[8%] top-3 bottom-0 rounded-xl border border-amber-500/25 bg-amber-950/40"
        />
        <div
          aria-hidden
          className="absolute inset-x-[4%] top-1.5 bottom-[4px] rounded-xl border border-amber-500/45 bg-amber-950/60"
        />
        {/* Shorter than the season poster frame by the two edges under it, so the row keeps its height. */}
        <div className="bg-background absolute inset-x-0 top-0 bottom-[8px] overflow-hidden rounded-xl border-2 border-amber-500/60 transition-colors group-hover:border-amber-500">
          <FadedPoster
            season={first}
            seriesPosterUrl={seriesPosterUrl}
            className="opacity-40 grayscale"
            blankLabel={t("web.detail.seasons.missingRunTitle", range)}
          />
          <div className="absolute inset-0 flex items-center justify-center">
            <span className={MISSING_PILL}>
              <CircleAlert className="h-3.5 w-3.5 shrink-0" aria-hidden />
              <span className="truncate">{t("web.detail.seasons.missingTag")}</span>
            </span>
          </div>
        </div>
      </div>
      <div className="px-0.5 pt-2.5">
        <div className="text-muted-foreground truncate text-[0.8125rem] font-semibold">
          {t("web.detail.seasons.missingRunTitle", range)}
        </div>
        <div className="text-muted-foreground group-hover:text-foreground flex min-w-0 items-center gap-1 text-xs">
          <ChevronsLeftRight className="h-3.5 w-3.5 shrink-0" aria-hidden />
          <span className="truncate">
            {t("web.detail.seasons.missingRunCount", { count: seasons.length })}
          </span>
        </div>
      </div>
    </button>
  );
}

/** Sits at each end of an unfolded run of missing seasons and folds it back. */
export function MissingSeasonFoldSlide({
  first,
  last,
  focusOnMount = false,
  onFold,
}: {
  first: number;
  last: number;
  /** Take focus when shown: the run card that had it just unfolded. */
  focusOnMount?: boolean;
  onFold: () => void;
}) {
  const t = useT();
  const ref = useFocusOnMount<HTMLButtonElement>(focusOnMount);
  return (
    <div className={SLIDE}>
      <button
        ref={ref}
        type="button"
        onClick={onFold}
        className="text-warning-label flex aspect-[2/3] w-full flex-col items-center justify-center gap-2 rounded-xl border-2 border-dashed border-amber-500/50 px-3 text-center text-sm font-semibold transition-colors hover:border-amber-500 hover:bg-amber-500/10"
      >
        <ChevronsRightLeft className="h-6 w-6" aria-hidden />
        <span>{t("web.detail.seasons.missingRunFold")}</span>
        <span className="text-warning-label text-xs font-medium">
          {t("web.detail.seasons.missingRun", { first, last })}
        </span>
      </button>
    </div>
  );
}
