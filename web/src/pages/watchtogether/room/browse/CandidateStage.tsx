import { useCallback, useEffect, useMemo, useState } from "react";
import { episodeSubtitle } from "@/lib/episodeCardLabels";
import type { WatchTogetherRoomMember } from "@/lib/watchTogether";
import { useSeasonEpisodes } from "@/hooks/queries/episodes";
import { useT } from "@/i18n";
import { isRemoteBack } from "@/hooks/useRemoteBackKey";
import { MovieDetailPanel } from "../picker/MovieDetailPanel";
import { SeriesDrilldown, spoilerRisk, type EpisodePick } from "../picker/SeriesDrilldown";
import { useMemberState } from "../picker/usePickerData";
import type { BrowseSelection } from "./BrowseShelf";

/** What the stage hands back once the viewer confirms: a movie or one episode. */
export interface CandidateChoice {
  content_id: string;
  content_type: "movie" | "episode";
  /** As stored; the suggestion sends it. */
  title: string;
  episode_number?: number | null;
  subtitle: string;
  poster_url: string;
  library_id?: number;
}

/**
 * A browse selection previewed on the stage. A movie shows its facts and
 * who has seen it with the confirm button; a series shows the episode list
 * with member dots, and picking an episode swaps the candidate to that
 * episode. Nothing reaches the server until the viewer confirms.
 */
export function CandidateStage(props: CandidateStageProps) {
  // Per-candidate state (episode ids, the picked episode) lives in a child
  // keyed on the item, so changing candidates resets it by remounting rather
  // than by an effect racing the drill-down's own reports.
  return (
    <CandidateBody
      key={JSON.stringify([props.selection.card.content_id, props.selection.episodeId])}
      {...props}
    />
  );
}

interface CandidateStageProps {
  selection: BrowseSelection;
  roomId: string;
  roomToken: string;
  members: WatchTogetherRoomMember[];
  /** "stage" in a host-pick lobby, "suggest" everywhere else. */
  verb: "stage" | "suggest";
  /** Title of what is currently staged, when confirming would replace it. */
  replaces?: string;
  busy: boolean;
  onConfirm: (choice: CandidateChoice) => void;
  onDismiss: () => void;
}

function CandidateBody({
  selection,
  roomId,
  roomToken,
  members,
  verb,
  replaces,
  busy,
  onConfirm,
  onDismiss,
}: CandidateStageProps) {
  const t = useT();
  const { card } = selection;
  const [episodeIds, setEpisodeIds] = useState<string[]>([]);
  const [pick, setPick] = useState<EpisodePick | null>(null);
  const isSeries = card.type === "series";
  const memberState = useMemberState(
    roomId,
    roomToken,
    members,
    isSeries ? episodeIds : [card.content_id],
  );
  const handleEpisodeIds = useCallback((ids: string[]) => setEpisodeIds(ids), []);
  const actionLabel =
    verb === "stage"
      ? t("web.watchTogether.candidate.stageForRoom")
      : t("web.watchTogether.candidate.suggestThis");

  const seasonEpisodesQuery = useSeasonEpisodes(
    pick ? pick.series.content_id : undefined,
    pick ? pick.seasonNumber : -1,
  );
  const seasonEpisodes = useMemo(
    () => (seasonEpisodesQuery.data?.episodes ?? []).filter((e) => e.files.length > 0),
    [seasonEpisodesQuery.data?.episodes],
  );
  const risk = useMemo(
    () => (pick ? spoilerRisk(pick.episode, seasonEpisodes, members, memberState.byId) : null),
    [pick, seasonEpisodes, members, memberState.byId],
  );

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (!isRemoteBack(event)) return;
      // Claimed, so the page-level Back key does not also leave the room.
      event.preventDefault();
      if (pick) setPick(null);
      else onDismiss();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [onDismiss, pick]);

  const confirmEpisode = (choice: EpisodePick) => {
    onConfirm({
      content_id: choice.episode.content_id,
      content_type: "episode",
      title: choice.episode.title,
      episode_number: choice.episode.episode_number,
      subtitle: `${choice.series.title} · ${episodeSubtitle(
        choice.series.episode_labels,
        choice.episode.air_date,
        choice.seasonNumber,
        choice.episode.episode_number,
        choice.episode.episode_number_end,
      )}`,
      poster_url: choice.series.poster_url ?? "",
      library_id: choice.series.library_id,
    });
  };
  if (!isSeries) {
    return (
      <MovieDetailPanel
        card={card}
        members={members}
        memberState={memberState.byId.get(card.content_id)}
        memberStateLoading={memberState.isLoading}
        actionLabel={actionLabel}
        replaces={replaces}
        busy={busy}
        onConfirm={() =>
          onConfirm({
            content_id: card.content_id,
            content_type: card.type === "episode" ? "episode" : "movie",
            title: card.title,
            subtitle: card.year ? String(card.year) : "",
            poster_url: card.poster_url ?? "",
            library_id: card.library_id,
          })
        }
        onClose={onDismiss}
      />
    );
  }

  return (
    <SeriesDrilldown
      series={card}
      members={members}
      memberStates={memberState.byId}
      onEpisodeIds={handleEpisodeIds}
      actionLabel={
        verb === "stage" ? t("web.watchTogether.candidate.stageIt") : t("watchParty.button.suggest")
      }
      initialSeason={selection.season}
      initialEpisodeId={selection.episodeId}
      picked={pick}
      risk={risk}
      replaces={replaces}
      busy={busy}
      confirmLabel={actionLabel}
      onPick={(choice, episodes) => {
        if (busy) return;
        if (
          verb === "stage" &&
          memberState.isSuccess &&
          !spoilerRisk(choice.episode, episodes, members, memberState.byId)
        ) {
          confirmEpisode(choice);
        } else setPick(choice);
      }}
      onConfirm={() => {
        if (pick) confirmEpisode(pick);
      }}
      onUnpick={() => setPick(null)}
      onClose={onDismiss}
    />
  );
}
