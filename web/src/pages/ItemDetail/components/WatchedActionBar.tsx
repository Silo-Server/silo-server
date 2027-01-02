import type { ItemDetail } from "@/api/types";
import { useToggleWatchlist } from "@/hooks/queries/watchlist";
import { useT } from "@/i18n";
import { episodeName } from "@/lib/episodeCardLabels";
import ActionBar, { type ActionBarProps } from "./ActionBar";
import { useCatchUpAction } from "./useCatchUpAction";
import { useDetailWatchedActions } from "./useDetailWatchedActions";

type WatchedActionProps =
  | "isWatched"
  | "watchedLabel"
  | "onToggleWatched"
  | "isUpdatingWatched"
  | "onMarkUnwatched"
  | "onToggleWatchlist"
  | "inWatchlist";

interface WatchedActionBarProps extends Omit<ActionBarProps, WatchedActionProps> {
  item: ItemDetail;
}

/** Keeps mutation lifecycle renders inside the season and episode action bars. */
export default function WatchedActionBar({ item, ...props }: WatchedActionBarProps) {
  const t = useT();
  const watchedActions = useDetailWatchedActions(item);
  const { mutate: toggleWatchlist } = useToggleWatchlist(item.content_id);
  const inWatchlist = item.user_state?.in_watchlist ?? false;
  // The server refuses seasons on the watchlist.
  const canToggleWatchlist = item.type === "episode" && item.user_state !== undefined;

  const catchUp = useCatchUpAction(item, props);
  return (
    <>
      <ActionBar
        {...props}
        {...watchedActions}
        {...catchUp.actions}
        itemTitle={episodeName(t, item.episode_number, item.title)}
        onToggleWatchlist={canToggleWatchlist ? () => toggleWatchlist(inWatchlist) : undefined}
        inWatchlist={inWatchlist}
      />
      {catchUp.dialog}
    </>
  );
}
