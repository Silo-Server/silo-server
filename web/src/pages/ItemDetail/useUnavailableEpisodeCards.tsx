import { useRef, useState } from "react";
import type { EpisodeListItem } from "@/api/types";
import {
  useCatalogItemDetail,
  useCatalogItemUnavailableEpisodes,
} from "@/hooks/queries/catalogRead";
import { useCreateMediaRequest, useRequestMediaDetail } from "@/hooks/queries/useRequests";
import { useMissingSeasonsRequestable } from "@/hooks/useCanRequest";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { useT } from "@/i18n";
import { requestInputFromMediaResult, seasonRequestable } from "@/lib/mediaRequests";
import {
  groupMissingRuns,
  splitUnavailableEpisodes,
  unavailableArtwork,
} from "@/lib/upcomingEpisodes";
import {
  MissingEpisodeCard,
  MissingFoldCard,
  type MissingRequestState,
  MissingStackCard,
  UpcomingEpisodeCard,
} from "./components/UnavailableEpisodeCards";
import type { EpisodeGridExtra } from "./components/SeasonEpisodeGrid";

/**
 * The cards a season's episode grid shows for episodes the library has no file
 * for: upcoming episodes, missing ones (runs of more than three folded into a
 * stack), and the season request a missing card offers. Requests name seasons,
 * so the request asks for this season, and it is offered exactly when the
 * series page would offer the season.
 */
/** The season whose episodes the grid lists: a season page's item, or a single-season show's only season. */
export interface UnavailableEpisodesSeason {
  content_id: string;
  season_number?: number | null;
  poster_url?: string;
  series_id?: string | null;
}

export function useUnavailableEpisodeCards(
  item: UnavailableEpisodesSeason,
  episodes: EpisodeListItem[],
  episodesLoading: boolean,
  libraryId?: number,
): EpisodeGridExtra[] {
  const t = useT();
  const { profile } = useCurrentProfile();
  const unavailable = useCatalogItemUnavailableEpisodes(item.content_id);
  const { data: seriesDetail } = useCatalogItemDetail(item.series_id ?? undefined, libraryId);
  const spoilerPrefs = useEpisodeSpoilerPrefs();
  // Unfolded stacks, keyed by their first episode.
  const [unfolded, setUnfolded] = useState<ReadonlySet<string>>(new Set());
  // The card that takes focus next, because the one that had it is gone: a
  // stack's leading Fold card when it unfolds, the stack when it folds back.
  const [refocus, setRefocus] = useState<string | null>(null);
  // The page can move to another season without remounting: start it folded.
  // A request this page sent succeeded: the season reads Requested from then
  // on, even before (or if never) the request detail catches up.
  const [requestSent, setRequestSent] = useState(false);
  const [stateSeason, setStateSeason] = useState(item.content_id);
  if (stateSeason !== item.content_id) {
    setStateSeason(item.content_id);
    setUnfolded(new Set());
    setRefocus(null);
    setRequestSent(false);
  }

  const split = episodesLoading
    ? { upcoming: [], missing: [] }
    : splitUnavailableEpisodes(unavailable, episodes);
  const artFor = (episode: EpisodeListItem) =>
    unavailableArtwork(episode, item.poster_url, seriesDetail?.poster_url, {
      hideStills: spoilerPrefs.hideImages,
    });

  const seriesTmdbID = Number(seriesDetail?.tmdb_id) || 0;
  const requestable = useMissingSeasonsRequestable(
    Boolean(profile?.id) && seriesTmdbID > 0 && split.missing.length > 0,
  );
  const { data: requestDetail } = useRequestMediaDetail("series", seriesTmdbID, {
    enabled: requestable,
  });
  const createRequest = useCreateMediaRequest();
  // isPending only turns true on the next render, so a double click would
  // otherwise send the request twice.
  const sending = useRef(false);
  const requestSeason = requestDetail?.seasons?.find(
    (season) => season.season_number === item.season_number,
  );
  const request: MissingRequestState =
    !requestable || !requestDetail
      ? { kind: "none" }
      : requestSent || requestSeason?.requested
        ? { kind: "requested" }
        : requestDetail.request.requestable && requestSeason && seasonRequestable(requestSeason)
          ? {
              kind: "requestable",
              seasonLabel:
                requestSeason.season_number === 0
                  ? t("web.detail.seasons.specials")
                  : t("web.detail.seasons.numbered", { season: requestSeason.season_number }),
              pending: createRequest.isPending,
              onRequest: () => {
                if (sending.current) return;
                sending.current = true;
                createRequest.mutate(
                  {
                    ...requestInputFromMediaResult(requestDetail),
                    seasons: [requestSeason.season_number],
                  },
                  {
                    onSuccess: () => setRequestSent(true),
                    onSettled: () => (sending.current = false),
                  },
                );
              },
            }
          : { kind: "none" };

  const setFolded = (key: string, open: boolean) => {
    setRefocus(open ? `${key}:start` : key);
    setUnfolded((prev) => {
      const next = new Set(prev);
      if (open) next.add(key);
      else next.delete(key);
      return next;
    });
  };
  const missingCard = (episode: EpisodeListItem): EpisodeGridExtra => ({
    key: episode.content_id,
    episodeNumber: episode.episode_number,
    node: <MissingEpisodeCard episode={episode} art={artFor(episode)} request={request} />,
  });

  const groups = groupMissingRuns(
    split.missing,
    [...episodes, ...split.upcoming].map((episode) => episode.episode_number),
  );
  const missingCards = groups.flatMap((group): EpisodeGridExtra[] => {
    if (group.kind === "single") return [missingCard(group.episode)];
    const [first] = group.episodes;
    const last = group.episodes[group.episodes.length - 1] ?? first;
    const key = `stack:${first.content_id}`;
    if (!unfolded.has(key)) {
      return [
        {
          key,
          episodeNumber: first.episode_number,
          node: (
            <MissingStackCard
              episodes={group.episodes}
              art={artFor(first)}
              request={request}
              focusOnMount={refocus === key}
              onExpand={() => setFolded(key, true)}
            />
          ),
        },
      ];
    }
    // A Fold card at each end, so a long unfolded run folds back from either side.
    const fold = (end: string, episodeNumber: number): EpisodeGridExtra => ({
      key: `${key}:${end}`,
      episodeNumber,
      node: (
        <MissingFoldCard
          count={group.episodes.length}
          focusOnMount={refocus === `${key}:${end}`}
          onFold={() => setFolded(key, false)}
        />
      ),
    });
    return [
      fold("start", first.episode_number),
      ...group.episodes.map(missingCard),
      fold("end", last.episode_number),
    ];
  });

  return [
    ...missingCards,
    ...split.upcoming.map((episode) => ({
      key: episode.content_id,
      episodeNumber: episode.episode_number,
      node: <UpcomingEpisodeCard episode={episode} art={artFor(episode)} />,
    })),
  ];
}
