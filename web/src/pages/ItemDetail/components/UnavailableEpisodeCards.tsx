import {
  Bell,
  BellRing,
  CalendarClock,
  ChevronsLeftRight,
  ChevronsRightLeft,
  CircleAlert,
  Clock,
  Loader2,
  Plus,
} from "lucide-react";
import { useEffect, useId, useRef, useState } from "react";
import type { EpisodeListItem } from "@/api/types";
import { useT } from "@/i18n";
import { formatDate, parseCalendarDate } from "@/lib/datetime";
import { formatEpisodeLabel, labelsEpisodesByAirDate } from "@/lib/episodeCardLabels";
import { formatEpisodeRangeCode } from "@/lib/episodeRange";
import type { UnavailableArtwork } from "@/lib/upcomingEpisodes";
import { EpisodeTitleText } from "./EpisodeCardCaption";
import { episodeCardTitleParts } from "./episodeCardText";

/*
 * Cards for the episodes of a season the library has no file for, placed in
 * the season's episode grid by episode number:
 *   - upcoming (airs today or later): faded, dashed and hatched, "Airs – date";
 *   - missing (aired, no file): amber, "Aired date", with the season request;
 *   - a stack folding more than three missing episodes in a row, and the Fold
 *     cards that sit at both ends of an unfolded stack.
 * A series labeled by air date names its episodes by date instead of SxxEyy,
 * as its playable cards do.
 */

const CARD_FRAME = "rounded-[var(--radius-card,0.5rem)]";

/** "S01E04", or the air date on a series labeled by date. */
function episodeLabel(episode: EpisodeListItem, episodeLabels?: string): string {
  return formatEpisodeLabel({ ...episode, episode_labels: episodeLabels });
}

/** "S01E04 · Title"; on a series labeled by date, the title alone (or the date when untitled). */
function cardTitle(episode: EpisodeListItem, episodeLabels?: string): string {
  const { prefix, title } = episodeCardTitleParts(episode, episodeLabels);
  return `${prefix}${title ?? ""}`;
}

function airDate(episode: EpisodeListItem): string {
  return formatDate(episode.air_date ?? "", "medium");
}

/**
 * The card's art: an episode still fills the frame, a poster sits centred over
 * a blurred copy of itself. An image that fails to load gives way to the next
 * art in its fallback order.
 */
function UnavailableArt({ art, className }: { art: UnavailableArtwork; className: string }) {
  const [failed, setFailed] = useState<ReadonlySet<string>>(() => new Set());
  let shown = art;
  while (shown.kind !== "blank" && failed.has(shown.url)) shown = shown.fallback;
  if (shown.kind === "blank") {
    return (
      <div className="bg-muted flex h-full w-full items-center justify-center">
        <CalendarClock className="text-muted-foreground/40 h-8 w-8" aria-hidden />
      </div>
    );
  }
  const url = shown.url;
  const onFail = shown.onFail;
  const onError = () => {
    onFail?.();
    setFailed((prev) => new Set(prev).add(url));
  };
  if (shown.kind === "still") {
    return (
      <img
        src={url}
        alt=""
        decoding="async"
        loading="lazy"
        onError={onError}
        className={`h-full w-full object-cover ${className}`}
      />
    );
  }
  return (
    <div className={`relative h-full w-full overflow-hidden ${className}`}>
      <img
        src={url}
        alt=""
        aria-hidden
        onError={onError}
        className="absolute inset-0 h-full w-full scale-125 object-cover blur-xl"
      />
      <img
        src={url}
        alt=""
        decoding="async"
        loading="lazy"
        onError={onError}
        className="relative mx-auto h-full object-contain shadow-lg"
      />
    </div>
  );
}

function Tag({ tone, children }: { tone: "upcoming" | "missing"; children: string }) {
  return (
    <span
      className={
        tone === "upcoming"
          ? "border-primary/60 text-primary rounded-sm border px-1.5 py-px text-[0.625rem] font-bold tracking-wider uppercase"
          : "text-warning-label rounded-sm border border-amber-500/70 px-1.5 py-px text-[0.625rem] font-bold tracking-wider uppercase"
      }
    >
      {children}
    </span>
  );
}

function daysUntil(airs: string | null, now = new Date()): number | null {
  const date = parseCalendarDate(airs);
  if (!date) return null;
  const today = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  return Math.round((date.getTime() - today.getTime()) / 86_400_000);
}

/** An episode that airs today or later. */
export function UpcomingEpisodeCard({
  episode,
  art,
  episodeLabels,
}: {
  episode: EpisodeListItem;
  art: UnavailableArtwork;
  /** The series' episode labels: "air_date" names episodes by date. */
  episodeLabels?: string;
}) {
  const t = useT();
  const days = daysUntil(episode.air_date);
  const date = airDate(episode);
  const pill =
    days === 0 ? t("web.detail.upcoming.airsToday") : t("web.detail.upcoming.airs", { date });
  const relative =
    days === 1
      ? t("web.detail.upcoming.tomorrow")
      : days !== null && days > 1
        ? t("web.detail.upcoming.inDays", { count: days })
        : "";
  const title = cardTitle(episode, episodeLabels);
  return (
    <div
      className="select-none"
      role="group"
      aria-label={t("web.detail.upcoming.cardLabel", { title, date })}
    >
      <div
        className={`border-foreground/30 relative aspect-video overflow-hidden border-2 border-dashed ${CARD_FRAME}`}
      >
        <UnavailableArt art={art} className="opacity-25 grayscale" />
        {/* Diagonal hatching: the "not here yet" texture no aired card has. */}
        <div
          aria-hidden
          className="absolute inset-0"
          style={{
            backgroundImage:
              "repeating-linear-gradient(135deg, rgb(255 255 255 / 0.06) 0 2px, transparent 2px 10px)",
          }}
        />
        <div className="absolute inset-0 flex items-center justify-center">
          <span className="bg-primary text-primary-foreground inline-flex max-w-[calc(100%-1rem)] items-center gap-1.5 rounded-full px-3 py-1 text-xs font-semibold whitespace-nowrap shadow-md">
            <CalendarClock className="h-3.5 w-3.5 shrink-0" aria-hidden />
            <span className="truncate">{pill}</span>
          </span>
        </div>
      </div>
      <div className="mt-2 space-y-1">
        <p className="text-muted-foreground text-sm font-semibold italic">
          <EpisodeTitleText {...episodeCardTitleParts(episode, episodeLabels)} />
        </p>
        <p className="flex items-center gap-2 text-xs">
          <Tag tone="upcoming">{t("web.detail.upcoming.tag")}</Tag>
          {relative && <span className="text-muted-foreground">{relative}</span>}
        </p>
      </div>
    </div>
  );
}

/**
 * How a missing episode can be requested. Requests name whole seasons, so the
 * action asks for the episode's season, which brings its missing episodes.
 */
export type MissingRequestState =
  | { kind: "requestable"; seasonLabel: string; pending: boolean; onRequest: () => void }
  | { kind: "requested" }
  | {
      kind: "followable";
      seasonLabel: string;
      following: boolean;
      pending: boolean;
      onToggle: () => void;
    }
  | { kind: "none" };

/** The request chip in a missing card's corner. */
export function MissingRequestChip({ request }: { request: MissingRequestState }) {
  const t = useT();
  const hintId = useId();
  const chip =
    "bg-background/90 absolute end-2 bottom-2 z-10 inline-flex items-center gap-1 rounded-full px-2.5 py-1 text-xs font-semibold shadow-md backdrop-blur-sm";
  if (request.kind === "requestable") {
    const hint = t("web.detail.missing.requestHint", { season: request.seasonLabel });
    return (
      <>
        <button
          type="button"
          onClick={request.onRequest}
          disabled={request.pending}
          title={hint}
          aria-describedby={hintId}
          className={`${chip} text-foreground hover:bg-primary hover:text-primary-foreground transition-colors disabled:opacity-60`}
        >
          {request.pending ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden />
          ) : (
            <Plus className="h-3.5 w-3.5" aria-hidden />
          )}
          {t(request.pending ? "web.detail.missing.requesting" : "web.detail.missing.request")}
        </button>
        {/* Outside the button and hidden, so it describes the chip without joining
            its name or being read twice. */}
        <span id={hintId} hidden>
          {hint}
        </span>
      </>
    );
  }
  if (request.kind === "followable") {
    const hint = t(
      request.following ? "web.detail.missing.stopNotifyHint" : "web.detail.missing.notifyHint",
      { season: request.seasonLabel },
    );
    const Icon = request.pending ? Loader2 : request.following ? BellRing : Bell;
    return (
      <>
        <button
          type="button"
          onClick={request.onToggle}
          disabled={request.pending}
          aria-pressed={request.following}
          title={hint}
          aria-describedby={hintId}
          className={`${chip} text-foreground hover:bg-primary hover:text-primary-foreground transition-colors disabled:opacity-60`}
        >
          <Icon
            className={request.pending ? "h-3.5 w-3.5 animate-spin" : "h-3.5 w-3.5"}
            aria-hidden
          />
          {t(request.following ? "web.detail.missing.notifying" : "web.detail.missing.notifyMe")}
        </button>
        <span id={hintId} hidden>
          {hint}
        </span>
      </>
    );
  }
  if (request.kind === "requested") {
    return (
      <span className={`${chip} text-muted-foreground`}>
        <Clock className="h-3.5 w-3.5" aria-hidden />
        {t("web.detail.missing.requested")}
      </span>
    );
  }
  return null;
}

const MISSING_PILL =
  "inline-flex max-w-[calc(100%-1rem)] items-center gap-1.5 rounded-full bg-amber-500 px-3 py-1 text-xs font-semibold whitespace-nowrap text-black shadow-md";

/** An aired episode the library has no file for. */
export function MissingEpisodeCard({
  episode,
  art,
  request,
  episodeLabels,
}: {
  episode: EpisodeListItem;
  art: UnavailableArtwork;
  request: MissingRequestState;
  /** The series' episode labels: "air_date" names episodes by date. */
  episodeLabels?: string;
}) {
  const t = useT();
  const date = airDate(episode);
  const title = cardTitle(episode, episodeLabels);
  return (
    <div
      className="select-none"
      role="group"
      aria-label={t("web.detail.missing.cardLabel", { title, date })}
    >
      <div
        className={`@container relative aspect-video overflow-hidden border-2 border-amber-500/60 ${CARD_FRAME}`}
      >
        <UnavailableArt art={art} className="opacity-40 grayscale" />
        {/* A narrow card puts the pill at the top, clear of the request chip. */}
        <div className="absolute inset-0 flex items-center justify-center @max-[14rem]:items-start @max-[14rem]:pt-2">
          <span className={MISSING_PILL}>
            <CircleAlert className="h-3.5 w-3.5 shrink-0" aria-hidden />
            <span className="truncate">{t("web.detail.missing.aired", { date })}</span>
          </span>
        </div>
        <MissingRequestChip request={request} />
      </div>
      <div className="mt-2 space-y-1">
        <p className="text-muted-foreground text-sm font-semibold">
          <EpisodeTitleText {...episodeCardTitleParts(episode, episodeLabels)} />
        </p>
        <p className="flex items-center gap-2 text-xs">
          <Tag tone="missing">{t("web.detail.missing.tag")}</Tag>
        </p>
      </div>
    </div>
  );
}

/**
 * More than three missing episodes in a row, folded into one card so a long
 * gap does not bury the next episode the library has. Clicking it unfolds the
 * run in place.
 */
export function MissingStackCard({
  episodes,
  art,
  request,
  focusOnMount = false,
  onExpand,
  episodeLabels,
}: {
  episodes: [EpisodeListItem, ...EpisodeListItem[]];
  art: UnavailableArtwork;
  request: MissingRequestState;
  /** The series' episode labels: "air_date" names the run by its first and last dates. */
  episodeLabels?: string;
  /** Take focus when it appears, after a Fold card folded the run back into it. */
  focusOnMount?: boolean;
  onExpand: () => void;
}) {
  const t = useT();
  const expandRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (focusOnMount) expandRef.current?.focus();
  }, [focusOnMount]);
  const first = episodes[0];
  const last = episodes[episodes.length - 1] ?? first;
  const byAirDate = labelsEpisodesByAirDate(episodeLabels);
  // A series labelled by air date spans the run from its earliest to its
  // latest airing, since a postponed game airs after ones numbered after it.
  // Others span it by number, as the apps do.
  let start = first;
  let end = last;
  if (byAirDate) {
    const dated = episodes
      .filter((episode) => episode.air_date)
      .sort((a, b) => (a.air_date ?? "").localeCompare(b.air_date ?? ""));
    start = dated[0] ?? first;
    end = dated[dated.length - 1] ?? last;
  }
  const range = {
    first: episodeLabel(start, episodeLabels),
    last: episodeLabel(end, episodeLabels),
  };
  const sameDay = airDate(start) === airDate(end);
  // On a series labelled by air date the date is the run's name, so one day
  // names it once.
  const oneDay = byAirDate && sameDay;
  const caption = byAirDate
    ? oneDay
      ? range.first
      : t("web.detail.missing.stackDateRange", range)
    : formatEpisodeRangeCode(first.season_number, {
        episode_number: first.episode_number,
        episode_number_end: last.episode_number,
      });
  return (
    <div className="group select-none">
      {/* The front card is a full-size card, aligned with its neighbours. Two
          narrower cards sit behind it and show only their rounded bottoms,
          like a stack of notifications, in the space the caption gap would
          otherwise take. */}
      <div className="relative pb-2">
        <div
          aria-hidden
          className={`absolute inset-x-[8%] top-3 bottom-0 border border-amber-500/25 bg-amber-950/40 ${CARD_FRAME}`}
        />
        <div
          aria-hidden
          className={`absolute inset-x-[4%] top-1.5 bottom-1 border border-amber-500/45 bg-amber-950/60 ${CARD_FRAME}`}
        />
        <div
          className={`bg-background @container relative aspect-video overflow-hidden border-2 border-amber-500/60 transition-colors group-hover:border-amber-500 ${CARD_FRAME}`}
        >
          <UnavailableArt art={art} className="opacity-40 grayscale" />
          <button
            ref={expandRef}
            type="button"
            onClick={onExpand}
            aria-label={
              oneDay
                ? t("web.detail.missing.stackLabelOneDay", {
                    count: episodes.length,
                    date: range.first,
                  })
                : t("web.detail.missing.stackLabel", { count: episodes.length, ...range })
            }
            className={`focus-visible:ring-ring absolute inset-0 flex cursor-pointer flex-col items-center justify-center gap-1.5 focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset @max-[14rem]:justify-start @max-[14rem]:pt-2 ${CARD_FRAME}`}
          >
            <span className={MISSING_PILL}>
              <CircleAlert className="h-3.5 w-3.5 shrink-0" aria-hidden />
              <span className="truncate">
                {t("web.detail.missing.stackCount", { count: episodes.length })}
              </span>
            </span>
            <span className="bg-background/80 text-foreground hidden rounded-full px-2 py-0.5 text-[0.6875rem] font-medium backdrop-blur-sm @[14rem]:inline">
              {sameDay
                ? t("web.detail.missing.aired", { date: airDate(start) })
                : t("web.detail.missing.stackAired", {
                    first: airDate(start),
                    last: airDate(end),
                  })}
            </span>
          </button>
          <MissingRequestChip request={request} />
        </div>
      </div>
      <div className="space-y-1">
        <p className="text-muted-foreground truncate text-sm font-semibold">{caption}</p>
        <p className="flex items-center gap-2 text-xs">
          <Tag tone="missing">{t("web.detail.missing.tag")}</Tag>
          <button
            type="button"
            onClick={onExpand}
            className="text-muted-foreground hover:text-foreground inline-flex min-w-0 items-center gap-1 whitespace-nowrap"
          >
            <ChevronsLeftRight className="h-3.5 w-3.5 shrink-0" aria-hidden />
            <span className="truncate">{t("web.detail.missing.showAll")}</span>
          </button>
        </p>
      </div>
    </div>
  );
}

/** Sits at each end of an unfolded run of missing episodes and folds it back into a stack. */
export function MissingFoldCard({
  count,
  focusOnMount = false,
  onFold,
}: {
  count: number;
  /** Take focus when shown: the stack that had it just unfolded into this run. */
  focusOnMount?: boolean;
  onFold: () => void;
}) {
  const t = useT();
  const foldRef = useRef<HTMLButtonElement>(null);
  const titleId = useId();
  const countId = useId();
  useEffect(() => {
    if (focusOnMount) foldRef.current?.focus();
  }, [focusOnMount]);
  return (
    <button
      ref={foldRef}
      type="button"
      aria-labelledby={`${titleId} ${countId}`}
      onClick={onFold}
      className={`text-warning-label flex aspect-video w-full flex-col items-center justify-center gap-2 border-2 border-dashed border-amber-500/50 px-3 text-center text-sm font-semibold transition-colors hover:border-amber-500 hover:bg-amber-500/10 ${CARD_FRAME}`}
    >
      <ChevronsRightLeft className="h-6 w-6" aria-hidden />
      <span id={titleId}>{t("web.detail.missing.fold")}</span>
      <span id={countId} className="text-warning-label text-xs font-medium">
        {t("web.detail.missing.stackCount", { count })}
      </span>
    </button>
  );
}
