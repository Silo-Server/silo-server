import type { ItemDetail } from "@/api/types";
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
  | "onMarkUnwatched";

interface WatchedActionBarProps extends Omit<ActionBarProps, WatchedActionProps> {
  item: ItemDetail;
}

/** Keeps mutation lifecycle renders inside the episode action bar. */
export default function WatchedActionBar({ item, ...props }: WatchedActionBarProps) {
  const t = useT();
  const watchedActions = useDetailWatchedActions(item);

  const catchUp = useCatchUpAction(item, props);
  return (
    <>
      <ActionBar
        {...props}
        {...watchedActions}
        {...catchUp.actions}
        itemTitle={episodeName(t, item.episode_number, item.title)}
      />
      {catchUp.dialog}
    </>
  );
}
