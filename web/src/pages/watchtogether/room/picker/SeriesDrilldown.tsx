import { useEffect, useMemo, useRef, useState } from "react";
import { ClampedText } from "@/components/ClampedText";
import {
  airDateWithTitle,
  episodeAirDateLabel,
  episodeName,
  episodeOwnTitle,
} from "@/lib/episodeCardLabels";
import { Play, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useSeasons, useSeasonEpisodes } from "@/hooks/queries/episodes";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import MachineTranslatedLabel from "@/pages/ItemDetail/components/MachineTranslatedLabel";
import { hasMachineTranslation } from "@/pages/ItemDetail/components/machineTranslation";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { codeNumber, useT, type Translate } from "@/i18n";
import EpisodeRangeBadge from "@/components/EpisodeRangeBadge";
import { formatEpisodeNumberRange } from "@/lib/episodeRange";
import { isEpisodeStill, isEpisodeUnwatched, SPOILER_IMAGE_CLASS } from "@/lib/episodeSpoilers";
import { decodeThumbhash } from "@/lib/thumbhash";
import { cn } from "@/lib/utils";
import { countRegularSeasons, getSeasonDisplayTitle } from "@/lib/seasonLabels";
import type { EpisodeListItem, Season } from "@/api/types";
import type { ItemMemberState } from "@/api/v2/watchTogetherMemberState";
import type { WatchTogetherRoomMember } from "@/lib/watchTogether";
import { DotsLegend, EpisodeStateDots } from "./EpisodeStateDots";
import { memberKey, memberTints } from "../members";
import type { PickerCard } from "./PickerRow";

export interface EpisodePick {
  episode: EpisodeListItem;
  series: PickerCard;
  seasonNumber: number;
}

/**
 * "Next up for N of you": the lowest episode in this season that is unseen or
 * in progress for the most members. Episodes the whole room has watched do
 * not count.
 */
export function nextUpForRoom(
  episodes: EpisodeListItem[],
  members: WatchTogetherRoomMember[],
  states: Map<string, ItemMemberState>,
): { episode: EpisodeListItem; count: number } | null {
  let best: { episode: EpisodeListItem; count: number } | null = null;
  const claimed = new Set<string>();
  for (const episode of episodes) {
    const state = states.get(episode.content_id);
    let count = 0;
    for (const member of members) {
      const key = memberKey(member);
      if (claimed.has(key)) continue;
      const s =
        state?.members.find((m) => `${m.user_id}:${m.profile_id}` === key)?.state ?? "unseen";
      if (s !== "watched") {
        count++;
        claimed.add(key);
      }
    }
    if (count > 0 && (!best || count > best.count)) best = { episode, count };
    if (claimed.size === members.length) break;
  }
  return best;
}

/** Members who have not seen an earlier episode in the season than the pick. */
export function spoilerRisk(
  pick: EpisodeListItem,
  episodes: EpisodeListItem[],
  members: WatchTogetherRoomMember[],
  states: Map<string, ItemMemberState>,
): { names: string[]; episodeNumber: number } | null {
  const earlier = episodes.filter((e) => e.episode_number < pick.episode_number);
  for (const episode of earlier) {
    const state = states.get(episode.content_id);
    const names = members
      .filter((member) => {
        const key = memberKey(member);
        const s =
          state?.members.find((m) => `${m.user_id}:${m.profile_id}` === key)?.state ?? "unseen";
        return s === "unseen";
      })
      .map((m) => m.display_name);
    if (names.length > 0 && names.length < members.length) {
      return { names, episodeNumber: episode.episode_number };
    }
  }
  return null;
}

/** The current profile's progress, separate from the room's episode dots. */
function seasonProgressLabel(season: Season, t: Translate) {
  const u = season.user_data;
  if (!u) return null;
  const seen = u.watched_count;
  const total = seen + u.unplayed_count;
  if (total === 0) return null;
  if (seen === 0 && u.in_progress_count === 0) return t("web.watchTogether.series.unwatched");
  if (seen === total) return t("web.watchTogether.series.allWatched");
  return t("web.watchTogether.series.watchedOf", { seen: seen, total: total });
}

function EpisodeStill({ episode, hidden }: { episode: EpisodeListItem; hidden: boolean }) {
  const [loaded, setLoaded] = useState(false);
  const thumbhash = episode.still_thumbhash ? decodeThumbhash(episode.still_thumbhash) : "";
  return (
    <div
      className="media-card-image bg-surface hidden aspect-video w-28 shrink-0 @xl:block @3xl:w-36"
      style={
        !hidden && thumbhash
          ? { backgroundImage: `url(${thumbhash})`, backgroundSize: "cover" }
          : undefined
      }
    >
      {episode.still_url ? (
        <img
          src={episode.still_url}
          alt=""
          loading="lazy"
          onLoad={() => setLoaded(true)}
          className={cn(
            "h-full w-full object-cover transition-opacity duration-300",
            loaded ? "opacity-100" : "opacity-0",
            hidden && SPOILER_IMAGE_CLASS,
          )}
        />
      ) : null}
    </div>
  );
}

export function SeriesDrilldown({
  series,
  members,
  memberStates,
  onEpisodeIds,
  actionLabel,
  initialSeason,
  initialEpisodeId,
  onUnpick,
  picked = null,
  risk = null,
  replaces,
  busy = false,
  confirmLabel,
  onPick,
  onConfirm,
  onClose,
}: {
  series: PickerCard;
  members: WatchTogetherRoomMember[];
  memberStates: Map<string, ItemMemberState>;
  /** Reports the visible episode ids so the parent can fetch their member state. */
  onEpisodeIds: (ids: string[]) => void;
  actionLabel: string;
  initialSeason?: number;
  initialEpisodeId?: string;
  onUnpick?: () => void;
  /** The episode awaiting confirmation, shown in the panel's own footer. */
  picked?: EpisodePick | null;
  risk?: { names: string[]; episodeNumber: number } | null;
  /** Title of what is currently staged, when confirming would replace it. */
  replaces?: string;
  busy?: boolean;
  confirmLabel?: string;
  onPick: (pick: EpisodePick, episodes: EpisodeListItem[]) => void;
  onConfirm?: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const detail = useCatalogItemDetail(series.content_id, series.library_id);
  const item = detail.data;
  // The series' episode labels: from the card, else from the fetched detail.
  const episodeLabels = series.episode_labels ?? item?.episode_labels;
  // A date-labeled series (sports) names the picked game by its air date.
  const pickedTitle = episodeOwnTitle(picked?.episode.episode_number, picked?.episode.title);
  const pickedAirDate = picked ? episodeAirDateLabel(episodeLabels, picked.episode.air_date) : null;
  const seasons = useSeasons(series.content_id);
  const spoilerPrefs = useEpisodeSpoilerPrefs();
  const seasonList = useMemo(() => seasons.data?.seasons ?? [], [seasons.data?.seasons]);
  const [season, setSeason] = useState<number | null>(initialSeason ?? null);
  // Without a season from the shelf, open where the viewer left off: the
  // season of the series' play target. The detail carries that season with
  // the target, so the season list's own targets need not agree with it; wait
  // for a detail refetch so a stale copy does not choose.
  const playSeasonNumber = item?.play_season_number;
  const resolvingSeason = seasons.isLoading || detail.isFetching;
  useEffect(() => {
    if (season !== null || seasonList.length === 0 || resolvingSeason) return;
    const resume = seasonList.find((s) => s.season_number === playSeasonNumber);
    const first = resume ?? seasonList.find((s) => !s.is_specials) ?? seasonList[0]!;
    setSeason(first.season_number);
  }, [season, seasonList, resolvingSeason, playSeasonNumber]);
  const episodesQuery = useSeasonEpisodes(
    season === null ? undefined : series.content_id,
    season ?? -1,
  );
  // Until a season is chosen the episode query is idle; keep the skeletons up
  // rather than flash an empty season.
  const loadingEpisodes = episodesQuery.isLoading || (season === null && resolvingSeason);
  const episodes = useMemo(
    () => (episodesQuery.data?.episodes ?? []).filter((e) => e.files.length > 0),
    [episodesQuery.data?.episodes],
  );
  const ids = useMemo(() => episodes.map((e) => e.content_id), [episodes]);
  useEffect(() => {
    onEpisodeIds(ids);
  }, [ids, onEpisodeIds]);
  const tints = memberTints(members);
  // Until member state has loaded every episode looks unseen and the first
  // one would claim "next up for everyone"; wait for the real answer.
  const nextUp = useMemo(
    () => (memberStates.size > 0 ? nextUpForRoom(episodes, members, memberStates) : null),
    [episodes, members, memberStates],
  );
  // Prefer the exact card (including an episode covered by a combined
  // file), then the viewer's play target. The group badge remains a hint.
  const targetId = initialEpisodeId ?? item?.play_content_id;
  const focusId =
    episodes.find(
      (episode) =>
        episode.content_id === targetId ||
        episode.spanned_episodes?.some((part) => part.content_id === targetId),
    )?.content_id ??
    nextUp?.episode.content_id ??
    (memberStates.size ? episodes[0]?.content_id : undefined);
  const viewerMoved = useRef(false);
  const listRef = useRef<HTMLUListElement | null>(null);
  const scrolledForRef = useRef<string | null>(null);
  useEffect(() => {
    if (!focusId || scrolledForRef.current || viewerMoved.current) return;
    const row = Array.from(listRef.current?.children ?? []).find(
      (child) => child.getAttribute("data-episode") === focusId,
    );
    if (!row) return;
    scrolledForRef.current = focusId;
    row.querySelector("button")?.focus({ preventScroll: true });
    row.scrollIntoView?.({ block: "center" });
  }, [focusId]);

  const [backdropLoaded, setBackdropLoaded] = useState(false);
  const [posterLoaded, setPosterLoaded] = useState(false);
  const posterUrl = item?.poster_url || series.poster_url;
  const thumbhash =
    item?.poster_thumbhash || series.poster_thumbhash
      ? decodeThumbhash(item?.poster_thumbhash || series.poster_thumbhash!)
      : "";
  const meta: string[] = [];
  if (item?.year ?? series.year) meta.push(String(item?.year ?? series.year));
  if (item?.content_rating) meta.push(item.content_rating);
  if (item?.genres?.length) meta.push(item.genres.slice(0, 2).join(", "));
  const seasonCount = countRegularSeasons(seasonList);
  if (seasonCount > 0) {
    meta.push(
      t("web.watchTogether.series.seasonCount", { count: seasonCount, count_text: seasonCount }),
    );
  }
  const currentSeason = seasonList.find((s) => s.season_number === season);
  const pickLabel = (episode: EpisodeListItem) =>
    t("web.watchTogether.series.pickLabel", {
      action: actionLabel,
      season: season ?? episode.season_number,
      episode: formatEpisodeNumberRange(episode),
    });
  const seasonHeading = currentSeason
    ? getSeasonDisplayTitle(currentSeason)
    : t("web.watchTogether.series.episodes");

  return (
    <div
      onFocusCapture={() => {
        viewerMoved.current = true;
      }}
      className="surface-panel-subtle @container relative flex max-h-[min(78vh,56rem)] min-h-0 flex-col overflow-hidden rounded-xl"
    >
      <div className="relative shrink-0">
        {item?.backdrop_url ? (
          <img
            src={item.backdrop_url}
            alt=""
            className={`absolute inset-0 h-full w-full object-cover transition-opacity duration-700 ${
              backdropLoaded ? "opacity-30" : "opacity-0"
            }`}
            onLoad={() => setBackdropLoaded(true)}
          />
        ) : null}
        <div className="from-surface via-surface/85 absolute inset-0 bg-gradient-to-t to-transparent" />
        <div className="relative flex items-end gap-4 p-4 pt-8">
          <div
            className="media-card-image aspect-[2/3] w-16 shrink-0 shadow-lg @xl:w-20"
            style={
              thumbhash
                ? { backgroundImage: `url(${thumbhash})`, backgroundSize: "cover" }
                : undefined
            }
          >
            {posterUrl ? (
              <img
                src={posterUrl}
                alt=""
                className={`h-full w-full object-cover transition-opacity duration-300 ${posterLoaded ? "opacity-100" : "opacity-0"}`}
                onLoad={() => setPosterLoaded(true)}
              />
            ) : null}
          </div>
          <div className="min-w-0 flex-1 pb-0.5">
            <p className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
              {t("web.watchTogether.series.eyebrow")}
            </p>
            <ClampedText
              as="h3"
              text={series.title}
              className="line-clamp-2 text-base leading-tight font-semibold"
            />
            {meta.length > 0 ? (
              <p className="text-muted-foreground mt-1 text-xs">{meta.join(" · ")}</p>
            ) : null}
            {item?.overview ? (
              <ClampedText
                text={item.overview}
                className="text-muted-foreground mt-1 line-clamp-2 max-w-3xl text-xs leading-relaxed"
              >
                {hasMachineTranslation(item.machine_translated_fields) && (
                  <MachineTranslatedLabel compact className="ms-1.5 align-middle" />
                )}
              </ClampedText>
            ) : detail.isLoading ? (
              <Skeleton className="mt-1.5 h-3 w-64 rounded" />
            ) : null}
          </div>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          onClick={onClose}
          aria-label={t("web.watchTogether.series.close")}
          className="absolute end-2 top-2 bg-black/30 hover:bg-black/50"
        >
          <X className="size-4" />
        </Button>
      </div>

      <div className="flex min-h-0 flex-1 flex-col @2xl:flex-row">
        {/* Seasons: a vertical list on wide screens, chips on narrow ones. */}
        <nav
          aria-label={t("web.watchTogether.series.seasons")}
          className="border-border/60 overlay-scroll flex shrink-0 gap-1.5 overflow-x-auto border-b px-3 py-2 @2xl:w-44 @2xl:flex-col @2xl:overflow-y-auto @2xl:border-e @2xl:border-b-0 @2xl:px-2 @2xl:py-3"
        >
          {seasonList.map((s) => {
            const active = season === s.season_number;
            const progress = seasonProgressLabel(s, t);
            return (
              <button
                key={s.season_number}
                type="button"
                onClick={() => {
                  onUnpick?.();
                  setSeason(s.season_number);
                }}
                aria-pressed={active}
                className={`flex shrink-0 flex-col rounded-lg px-3 py-1.5 text-start transition-colors @2xl:w-full ${
                  active
                    ? "bg-foreground/10 text-foreground"
                    : "text-muted-foreground hover:text-foreground hover:bg-white/[0.05]"
                }`}
              >
                <span className="text-xs font-semibold whitespace-nowrap">
                  {getSeasonDisplayTitle(s)}
                </span>
                {progress ? (
                  <span className="text-muted-foreground text-[0.625rem]">
                    {t("web.watchTogether.series.youProgress", { progress })}
                  </span>
                ) : null}
              </button>
            );
          })}
        </nav>

        <div className="flex min-h-0 min-w-0 flex-1 flex-col">
          <div className="border-border/60 flex shrink-0 items-center justify-between gap-3 border-b px-4 py-2">
            <span className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
              {!loadingEpisodes && episodes.length > 0
                ? t("web.watchTogether.series.seasonEpisodes", {
                    season: seasonHeading,
                    count: episodes.length,
                    count_text: episodes.length,
                  })
                : seasonHeading}
            </span>
            {members.length > 0 ? (
              <span className="hidden @xl:block">
                <DotsLegend />
              </span>
            ) : null}
          </div>
          <ul
            ref={listRef}
            className="overlay-scroll flex min-h-0 flex-1 flex-col gap-1 overflow-y-auto px-2 py-2"
          >
            {loadingEpisodes
              ? Array.from({ length: 5 }).map((_, i) => (
                  <li key={i} className="bg-surface h-20 animate-pulse rounded-lg" />
                ))
              : episodes.map((episode) => {
                  const isNext = nextUp?.episode.content_id === episode.content_id;
                  const isPicked = picked?.episode.content_id === episode.content_id;
                  const unwatched = isEpisodeUnwatched(episode.user_data);
                  // The fetched detail carries the series' episode labels when
                  // the card it was opened from does not, so the staged pick
                  // keeps naming a date-labeled game by its date.
                  const pick = () =>
                    onPick(
                      {
                        episode,
                        series: { ...series, episode_labels: episodeLabels },
                        seasonNumber: season ?? episode.season_number,
                      },
                      episodes,
                    );
                  return (
                    <li
                      key={episode.content_id}
                      data-episode={episode.content_id}
                      className={`group/row focus-within:outline-primary flex items-start gap-3 rounded-lg p-2 transition-colors focus-within:outline-2 focus-within:outline-offset-1 ${
                        isPicked
                          ? "ring-primary/60 bg-white/[0.06] ring-1"
                          : isNext
                            ? "bg-white/[0.05]"
                            : "hover:bg-white/[0.03]"
                      }`}
                    >
                      <button
                        type="button"
                        onClick={pick}
                        aria-label={pickLabel(episode)}
                        className="flex min-w-0 flex-1 items-start gap-3 text-start"
                      >
                        <EpisodeStill
                          episode={episode}
                          hidden={
                            spoilerPrefs.hideImages &&
                            unwatched &&
                            isEpisodeStill(episode.still_is_episode_still)
                          }
                        />
                        <span className="min-w-0 flex-1">
                          {isNext && nextUp ? (
                            <span className="block text-[0.625rem] font-semibold tracking-[0.16em] text-emerald-300/90 uppercase">
                              {t("web.watchTogether.series.nextUp", {
                                count: nextUp.count,
                                count_text: nextUp.count,
                              })}
                            </span>
                          ) : null}
                          <span className="flex items-baseline gap-2">
                            <span className="text-muted-foreground shrink-0 text-xs font-semibold tabular-nums">
                              {/* A date-labeled series (sports) names the game by its date. */}
                              {episodeAirDateLabel(episodeLabels, episode.air_date) ??
                                t("web.watchTogether.common.episodeNumber", {
                                  number: formatEpisodeNumberRange(episode),
                                })}
                            </span>
                            <span dir="auto" className="bidi-text truncate text-sm font-medium">
                              {episodeName(t, episode.episode_number, episode.title)}
                            </span>
                            <EpisodeRangeBadge episode={episode} />
                            <span className="text-muted-foreground shrink-0 text-xs">
                              {episode.runtime
                                ? t("web.watchTogether.series.runtime", {
                                    minutes: episode.runtime,
                                  })
                                : ""}
                            </span>
                            {episode.overview &&
                              !(spoilerPrefs.hideOverviews && unwatched) &&
                              hasMachineTranslation(episode.machine_translated_fields) && (
                                <MachineTranslatedLabel compact className="shrink-0 self-center" />
                              )}
                          </span>
                          {episode.overview && !(spoilerPrefs.hideOverviews && unwatched) ? (
                            <ClampedText
                              as="span"
                              text={episode.overview}
                              className="text-muted-foreground mt-0.5 line-clamp-2 text-xs leading-relaxed"
                            />
                          ) : null}
                          <span className="mt-1.5 block">
                            <EpisodeStateDots
                              members={members}
                              tints={tints}
                              states={memberStates.get(episode.content_id)?.members}
                            />
                          </span>
                        </span>
                      </button>
                      <Button
                        type="button"
                        size="sm"
                        variant={isNext ? "default" : "outline"}
                        className={`mt-1 shrink-0 gap-1.5 ${isNext || isPicked ? "" : "pointer-reveal"}`}
                        onClick={pick}
                      >
                        {isNext ? <Play className="size-3" /> : null}
                        {actionLabel}
                      </Button>
                    </li>
                  );
                })}
            {!loadingEpisodes && episodes.length === 0 ? (
              <li className="text-muted-foreground px-2 py-8 text-center text-sm">
                {t("web.watchTogether.series.noEpisodes")}
              </li>
            ) : null}
          </ul>
        </div>
      </div>

      {picked && onConfirm ? (
        <div className="border-border/60 flex shrink-0 flex-wrap items-center gap-x-3 gap-y-2 border-t px-4 py-3">
          <div className="min-w-0 flex-1">
            <p className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
              {t("web.watchTogether.series.yourPick")}
            </p>
            <p className="truncate text-sm font-semibold">
              {pickedAirDate
                ? airDateWithTitle(pickedAirDate, pickedTitle)
                : t(
                    pickedTitle
                      ? "web.watchTogether.series.pickedEpisode"
                      : "web.watchTogether.common.episodeCode",
                    {
                      season: codeNumber(picked.seasonNumber),
                      episode: codeNumber(picked.episode.episode_number),
                      title: pickedTitle,
                    },
                  )}
            </p>
            {risk ? (
              <p className="text-xs text-amber-300">
                {t("web.watchTogether.series.spoilerRisk", {
                  count: risk.names.length,
                  names: risk.names.reduce((joined, name) =>
                    t("web.watchTogether.common.nameAnd", { first: joined, second: name }),
                  ),
                  episode: risk.episodeNumber,
                })}
              </p>
            ) : replaces ? (
              <p className="text-muted-foreground text-xs">
                {t("web.watchTogether.common.replaces", { title: replaces })}
              </p>
            ) : null}
          </div>
          <Button type="button" variant="ghost" onClick={onUnpick ?? onClose} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button type="button" onClick={onConfirm} disabled={busy}>
            {busy ? t("web.watchTogether.common.working") : (confirmLabel ?? actionLabel)}
          </Button>
        </div>
      ) : null}
    </div>
  );
}
