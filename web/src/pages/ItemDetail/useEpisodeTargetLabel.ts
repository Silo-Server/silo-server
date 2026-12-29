import type { EpisodeListItem, ItemDetail } from "@/api/types";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { formatEpisodeLabel, labelsEpisodesByAirDate } from "@/lib/episodeCardLabels";

/** A combined file supplies the other episode's number, but only its detail has its date. */
export function useEpisodeTargetLabel(
  row: EpisodeListItem | ItemDetail | undefined,
  contentId: string | undefined,
  episodeLabels: string | undefined,
  libraryId: number | undefined,
) {
  const part =
    row && "spanned_episodes" in row
      ? row.spanned_episodes?.find((episode) => episode.content_id === contentId)
      : undefined;
  const { data } = useCatalogItemDetail(
    part && labelsEpisodesByAirDate(episodeLabels) ? part.content_id : undefined,
    libraryId,
  );
  const number = part?.episode_number ?? row?.episode_number;
  if (row?.season_number == null || number == null) return undefined;
  return formatEpisodeLabel({
    season_number: row.season_number,
    episode_number: number,
    air_date: part ? data?.air_date : row.air_date,
    episode_labels: episodeLabels,
  });
}
