import {
  captureSuggestionDraft,
  createRoomSuggestion,
} from "@/api/v2/watchTogetherSuggestionCreate";
import { selectRoomItem } from "@/api/v2/watchTogetherSelection";
import { useCallback, useMemo, useState } from "react";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { useItemEpisodes } from "@/hooks/queries/episodes";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { useT } from "@/i18n";
import { episodeSubtitle } from "@/lib/episodeCardLabels";
import type { ItemDetail, Season } from "@/api/types";
import type { ActionBarWatchTogether } from "@/pages/ItemDetail/components/ActionBar";
import { useLiveRoomPresence, type LiveRoomPresence } from "./hooks/useLiveRoomPresence";
import { StartPartySheet, type StartPartyTarget } from "./StartPartySheet";

interface DetailWatchTogetherOptions {
  item: ItemDetail;
  /** The playable item this page would start: the movie, the episode, or a series' next-up episode. */
  target: StartPartyTarget | null;
  seriesId?: string;
  initialSeasonNumber?: number;
}

/**
 * Wires a detail page's item into the Watch Together menu group. Returns the
 * prop the action bar renders and the sheet to mount alongside it.
 */
export function useDetailWatchTogether(options: DetailWatchTogetherOptions) {
  const live = useLiveRoomPresence();
  const [open, setOpen] = useState(false);
  return useWatchTogetherMenu({ ...options, live, open, setOpen });
}

/**
 * The series page's Watch Together wiring. The party's default episode is the
 * one the play button starts. The server resolves each season's target with
 * the same rule as the series target, so the season holding it is the one
 * whose own target matches. A single-season show already reads that season's
 * episodes for its grid; a multi-season show reads them only once Start Party
 * opens or a live room could take a suggestion.
 */
export function useSeriesDetailWatchTogether({
  item,
  libraryId,
  seasons,
  seasonsPending,
  seasonsFetching,
}: {
  item: ItemDetail;
  libraryId?: number;
  seasons: Season[];
  /** The season list has not arrived yet. */
  seasonsPending: boolean;
  /** The season list is being read, for the first time or as a refresh. */
  seasonsFetching: boolean;
}) {
  const live = useLiveRoomPresence();
  const [open, setOpen] = useState(false);
  const nextUpSeason = item.play_content_id
    ? seasons.find((season) => season.play_content_id === item.play_content_id)
    : undefined;
  const readEpisodes = seasons.length === 1 || open || live !== null;
  const episodes = useItemEpisodes(readEpisodes ? nextUpSeason?.content_id : undefined, libraryId);
  // The list names the episode, or the multi-episode row that plays it when
  // the list folds it into one.
  const nextUpEpisode = episodes.data?.episodes.find(
    (episode) =>
      episode.content_id === item.play_content_id ||
      episode.spanned_episodes?.some((part) => part.content_id === item.play_content_id),
  );
  // Hold Create while a read that could still supply the target is
  // outstanding: the first season or episode read, or a refresh after the play
  // target moved past what the cached lists hold.
  const targetReadInFlight =
    nextUpSeason === undefined
      ? seasonsPending || seasonsFetching
      : episodes.isPending || episodes.isFetching;
  return useWatchTogetherMenu({
    item,
    live,
    open,
    setOpen,
    target: nextUpEpisode
      ? {
          content_id: item.play_content_id ?? nextUpEpisode.content_id,
          title: nextUpEpisode.title,
          subtitle: episodeSubtitle(
            item.episode_labels,
            nextUpEpisode.air_date,
            nextUpEpisode.season_number,
            nextUpEpisode.episode_number,
            nextUpEpisode.episode_number_end,
          ),
          poster_url: item.poster_url,
          poster_thumbhash: item.poster_thumbhash,
        }
      : null,
    // A failed read ends the wait, and Create then starts a party with
    // nothing staged.
    targetLoading: Boolean(item.play_content_id) && !nextUpEpisode && targetReadInFlight,
    seriesId: item.content_id,
    initialSeasonNumber: nextUpSeason?.season_number,
  });
}

function useWatchTogetherMenu({
  item,
  target,
  targetLoading,
  seriesId,
  initialSeasonNumber,
  live,
  open,
  setOpen,
}: DetailWatchTogetherOptions & {
  /** `target` is still loading, so the sheet holds Create until it arrives. */
  targetLoading?: boolean;
  live: LiveRoomPresence | null;
  open: boolean;
  setOpen: (open: boolean) => void;
}) {
  const t = useT();
  const navigate = useViewTransitionNavigate();

  const suggestToLive = useCallback(async () => {
    if (!live || !target) return;
    const draft = captureSuggestionDraft(live.room_id, live.token, {
      content_id: target.content_id,
      content_type: item.type === "movie" ? "movie" : "episode",
      title: target.title,
      subtitle: target.subtitle ?? "",
      poster_url: target.poster_url ?? "",
    });
    try {
      await createRoomSuggestion(draft);
      if (draft.authority && isCapturedProfileAuthorityActive(draft.authority)) {
        toast.success(t("web.watchTogether.detail.suggestedTo", { code: live.code }), {
          action: {
            label: t("web.watchTogether.detail.openRoom"),
            onClick: () =>
              navigate(`/rooms/${live.room_id}?room_token=${encodeURIComponent(live.token)}`),
          },
        });
      }
    } catch (error) {
      if (error instanceof StaleApiRequestContextError) return;
      toast.error(
        error instanceof Error ? error.message : t("web.watchTogether.common.suggestFailed"),
      );
    }
  }, [item.type, live, navigate, t, target]);

  const playInLive = useCallback(async () => {
    if (!live || !target) return;
    const authority = captureProfileRequestContext();
    try {
      await selectRoomItem(
        live.room_id,
        { content_id: target.content_id, library_id: target.library_id },
        authority,
      );
      if (authority && isCapturedProfileAuthorityActive(authority)) {
        navigate(`/rooms/${live.room_id}?room_token=${encodeURIComponent(live.token)}`);
      }
    } catch (error) {
      if (error instanceof StaleApiRequestContextError) return;
      toast.error(
        error instanceof Error
          ? error.message
          : t("web.watchTogether.detail.playFailed", { code: live.code }),
      );
    }
  }, [live, navigate, t, target]);

  const menu = useMemo<ActionBarWatchTogether | undefined>(() => {
    if (!target && !seriesId) return undefined;
    return {
      onStartParty: () => setOpen(true),
      liveRoom:
        live && target
          ? {
              code: live.code,
              onSuggest: () => void suggestToLive(),
              // Direct selection is the host's move in a host-pick room.
              onPlay:
                live.role === "host" && live.selection_mode === "host_pick"
                  ? () => void playInLive()
                  : undefined,
            }
          : undefined,
    };
  }, [live, playInLive, seriesId, setOpen, suggestToLive, target]);

  const sheet = (
    <StartPartySheet
      open={open}
      onOpenChange={setOpen}
      item={item}
      defaultTarget={target}
      targetLoading={targetLoading}
      seriesId={seriesId}
      initialSeasonNumber={initialSeasonNumber}
    />
  );

  return { menu, sheet };
}
