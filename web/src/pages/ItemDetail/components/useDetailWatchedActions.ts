import { useCallback } from "react";
import type { ItemDetail } from "@/api/types";
import { useWatchedStateMutation } from "@/hooks/queries/items";
import { useAppLanguage } from "@/i18n";
import { getWatchedActionLabel } from "../watchedState";

/**
 * The detail page's watched actions. A partly watched movie or episode,
 * rewatches included, offers Mark Watched, which records a play, and a Mark
 * Unwatched for the More menu. A season the library has no episodes of (a
 * missing or upcoming one) has nothing to mark, so it offers neither.
 */
export function useDetailWatchedActions(item: ItemDetail) {
  useAppLanguage();
  const { mutate: setWatched, isPending: isUpdatingWatched } = useWatchedStateMutation(item);
  // Leaf detail also carries the season counters, so read the position itself.
  const userData = item.user_data;
  const position =
    userData && "position_seconds" in userData ? (userData.position_seconds ?? 0) : 0;
  const inProgress = (item.type === "movie" || item.type === "episode") && position > 0;
  const isWatched = !inProgress && (userData?.played ?? false);
  const onToggleWatched = useCallback(() => setWatched(!isWatched), [isWatched, setWatched]);
  const markUnwatched = useCallback(() => setWatched(false), [setWatched]);
  const nothingToMark = item.type === "season" && item.episode_count === 0;

  return {
    watchedLabel: getWatchedActionLabel({ type: item.type, user_data: { played: isWatched } }),
    isWatched,
    onToggleWatched: nothingToMark ? undefined : onToggleWatched,
    isUpdatingWatched,
    onMarkUnwatched: inProgress ? markUnwatched : undefined,
  };
}
