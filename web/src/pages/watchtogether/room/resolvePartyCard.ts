import { fetchCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { getWatchTogetherRoomPicker } from "@/lib/watchTogether";
import { episodeSubtitle } from "@/lib/episodeCardLabels";
import type { LiveRoomPresence } from "../hooks/useLiveRoomPresence";
import type { PartyTitle } from "../hooks/useLiveTitleActions";

/** Resolve only on selection. An explicit episode or season takes priority
 * over the shared series bookmark. With no shared bookmark the choosing
 * profile's suggested episode is the fallback. Only the selected title
 * is shared, never the profile's private resume position. */
export async function resolvePartyCard(
  live: LiveRoomPresence,
  contentId: string,
  libraryId?: number,
): Promise<PartyTitle | null> {
  const item = await fetchCatalogItemDetail(contentId, libraryId);
  let target = item;
  if (item.type === "series" || item.type === "season") {
    const shared =
      item.type === "series"
        ? (await getWatchTogetherRoomPicker(live.room_id, live.token)).shared_history?.find(
            (entry) => entry.item.series_id === contentId,
          )?.item.content_id
        : undefined;
    const id = shared ?? item.play_content_id;
    if (!id) return null;
    target = await fetchCatalogItemDetail(id, libraryId);
    if (
      target.type !== "episode" ||
      (item.type === "series" && target.series_id && target.series_id !== item.content_id)
    )
      return null;
  }
  if (target.type !== "movie" && target.type !== "episode") return null;
  const subtitle =
    target.type === "episode" && target.season_number != null && target.episode_number != null
      ? [
          target.series_title,
          episodeSubtitle(
            target.episode_labels ?? item.episode_labels,
            target.air_date,
            target.season_number,
            target.episode_number,
          ),
        ]
          .filter(Boolean)
          .join(" · ")
      : undefined;
  return {
    content_type: target.type,
    content_id: target.content_id,
    library_id: libraryId,
    title: target.title,
    episode_number: target.episode_number,
    subtitle,
    poster_url:
      target.type === "movie"
        ? target.poster_url
        : item.type === "series"
          ? item.poster_url
          : undefined,
  };
}
