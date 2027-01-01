import { useEffect, useRef, useState, type ReactNode } from "react";
import type { EpisodeListItem } from "@/api/types";
import {
  useCatalogItemDetail,
  useCatalogItemUnavailableEpisodes,
} from "@/hooks/queries/catalogRead";
import { useSeasonRequest } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import type { RequestActionControls } from "@/hooks/useRequestAction";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { useT } from "@/i18n";
import {
  groupMissingRuns,
  splitUnavailableEpisodes,
  unavailableArtwork,
} from "@/lib/upcomingEpisodes";
import {
  MissingEpisodeCard,
  MissingFoldButton,
  type MissingRequestState,
  MissingStackCard,
  UpcomingEpisodeCard,
} from "./components/UnavailableEpisodeCards";
import type { UnavailableEpisodeCard } from "./seriesNavigation";
import { usePluginSeasonRequest } from "./usePluginSeasonRequest";

/** The selected season and its parent series. */
export interface UnavailableEpisodesSeason {
  content_id: string;
  season_number?: number | null;
  poster_url?: string;
  series_id?: string | null;
}

// Local days can be shorter or longer than 24 hours. A suspended page
// may miss its timeout, so check the date again when it becomes visible.
function useLocalDay(enabled: boolean) {
  const [, setDay] = useState(() => new Date().toDateString());
  useEffect(() => {
    if (!enabled) return;
    let timer: number;
    const schedule = () => {
      const now = new Date();
      const next = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1);
      window.clearTimeout(timer);
      timer = window.setTimeout(refresh, next.getTime() - now.getTime());
    };
    const refresh = () => {
      setDay(new Date().toDateString());
      schedule();
    };
    schedule();
    document.addEventListener("visibilitychange", refresh);
    return () => {
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [enabled]);
}

/**
 * The cards the episode carousel shows for episodes the library has no file
 * for: upcoming episodes, missing ones (runs of more than three folded into a
 * stack), and the season request a missing card offers. Requests name seasons,
 * so the request asks for this season; the server's request state for it
 * decides whether a card offers it. `episodeLabels` is the series' label mode:
 * "air_date" names the cards by date, as the playable cards are.
 * `requestControls` carry a season request to a plugin that runs requests; the
 * caller renders their dialog.
 */

export function useUnavailableEpisodeCards(
  item: UnavailableEpisodesSeason,
  episodes: EpisodeListItem[],
  episodesLoading: boolean,
  libraryId?: number,
  episodeLabels?: string,
  revealCard?: (key: string) => void,
  requestControls?: Pick<RequestActionControls, "request" | "isPending">,
): UnavailableEpisodeCard[] {
  const t = useT();
  const { profile } = useCurrentProfile();
  const unavailable = useCatalogItemUnavailableEpisodes(item.content_id, libraryId);
  useLocalDay(unavailable.length > 0);
  const split = episodesLoading
    ? { upcoming: [], missing: [] }
    : splitUnavailableEpisodes(unavailable, episodes);
  // The series' poster is only a gap card's fallback after the season's own,
  // and reading the series' detail has side effects (a watchlist sync, a
  // metadata refresh), so it is read only when a card can need it: the season
  // has no poster, or the poster it has now failed to load.
  const [failedSeasonPoster, setFailedSeasonPoster] = useState<string | null>(null);
  const seasonPosterFailed = !!item.poster_url && failedSeasonPoster === item.poster_url;
  const needsSeriesPoster =
    (!item.poster_url || seasonPosterFailed) && split.upcoming.length + split.missing.length > 0;
  const { data: seriesDetail } = useCatalogItemDetail(
    needsSeriesPoster ? (item.series_id ?? undefined) : undefined,
    libraryId,
  );
  const spoilerPrefs = useEpisodeSpoilerPrefs();
  // Unfolded stacks, keyed by their first episode.
  const [unfolded, setUnfolded] = useState<ReadonlySet<string>>(new Set());
  // The card that takes focus next, because the one that had it is gone: a
  // stack's leading Fold button when it unfolds, the stack when it folds back.
  const refocus = useRef<string | null>(null);
  const focusTarget = (key: string) => (button: HTMLButtonElement | null) => {
    if (button && refocus.current === key) {
      refocus.current = null;
      button.focus({ preventScroll: true });
    }
  };
  // The page can move to another season without remounting: start it folded.
  const [stateSeason, setStateSeason] = useState(item.content_id);
  if (stateSeason !== item.content_id) {
    setStateSeason(item.content_id);
    setUnfolded(new Set());
  }

  const artFor = (episode: EpisodeListItem) =>
    unavailableArtwork(episode, item.poster_url, seriesDetail?.poster_url, {
      // Until the settings are known, a still could be a spoiler the profile hides.
      hideStills: spoilerPrefs.hideImages || spoilerPrefs.unresolved === true,
      onSeasonPosterFail: () => setFailedSeasonPoster(item.poster_url ?? null),
    });

  const seasonRequest = usePluginSeasonRequest(
    useSeasonRequest(item, libraryId, Boolean(profile?.id) && split.missing.length > 0),
    item.season_number,
    requestControls,
  );
  // The server never offers season 0 (specials), so the season is numbered.
  const seasonLabel = t("web.detail.seasons.numbered", { season: item.season_number ?? 0 });
  const request: MissingRequestState =
    seasonRequest.kind === "requestable"
      ? {
          kind: "requestable",
          seasonLabel,
          pending: seasonRequest.pending,
          onRequest: seasonRequest.request,
        }
      : seasonRequest.kind === "followable"
        ? {
            kind: "followable",
            seasonLabel,
            following: seasonRequest.following,
            pending: seasonRequest.pending,
            onToggle: seasonRequest.toggle,
          }
        : seasonRequest;

  const toggleStack = (key: string, firstId?: string) => {
    const destination = firstId ?? key;
    refocus.current = destination;
    // The other end of a long run may be on a different carousel page.
    revealCard?.(destination);
    setUnfolded((prev) => {
      const next = new Set(prev);
      if (firstId) next.add(key);
      else next.delete(key);
      return next;
    });
  };
  const missingCard = (episode: EpisodeListItem, fold?: ReactNode): UnavailableEpisodeCard => ({
    key: episode.content_id,
    episode,
    node: (
      <MissingEpisodeCard
        episode={episode}
        fold={fold}
        art={artFor(episode)}
        request={request}
        episodeLabels={episodeLabels}
      />
    ),
  });

  const groups = groupMissingRuns(
    split.missing,
    [...episodes, ...split.upcoming].map((episode) => episode.episode_number),
  );
  const missingCards = groups.flatMap((group): UnavailableEpisodeCard[] => {
    if (group.kind === "single") return [missingCard(group.episode)];
    const [first] = group.episodes;
    const last = group.episodes[group.episodes.length - 1] ?? first;
    const key = `stack:${first.content_id}`;
    if (!unfolded.has(key)) {
      return [
        {
          key,
          episode: first,
          last,
          node: (
            <MissingStackCard
              episodes={group.episodes}
              art={artFor(first)}
              request={request}
              buttonRef={focusTarget(key)}
              onExpand={() => toggleStack(key, first.content_id)}
              episodeLabels={episodeLabels}
            />
          ),
        },
      ];
    }
    // Keep the Fold controls on the episodes themselves. A separate control
    // would use the last slot on a page and push the first episode off it.
    return group.episodes.map((episode) =>
      missingCard(
        episode,
        (episode === first || episode === last) && (
          <MissingFoldButton
            count={group.episodes.length}
            buttonRef={focusTarget(episode.content_id)}
            onFold={() => toggleStack(key)}
          />
        ),
      ),
    );
  });

  return [
    ...missingCards,
    ...split.upcoming.map((episode) => ({
      key: episode.content_id,
      episode,
      node: (
        <UpcomingEpisodeCard
          episode={episode}
          art={artFor(episode)}
          episodeLabels={episodeLabels}
        />
      ),
    })),
  ];
}
