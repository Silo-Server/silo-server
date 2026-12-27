import { useEffect, useRef, useState } from "react";
import { Link } from "react-router";
import { toast } from "sonner";

import { isNotFoundProblem, v2ErrorText } from "@/api/v2/request";
import { isTVDisabled, type TVChannel } from "@/api/v2/tv";
import { OnNowCard } from "@/components/tv/OnNowCard";
import { Button } from "@/components/ui/button";
import { useLiveTVAvailable, useSetTVFavorite, useTVOnNowBlocks } from "@/hooks/queries/tv";
import { useIsNearScreen } from "@/hooks/useIsNearScreen";
import { ON_NOW_IDLE_REFRESH_MS, useRefreshAt } from "@/hooks/useRefreshAt";
import { useServerNow } from "@/hooks/useServerNow";
import { useTVTimeZone } from "@/hooks/useTVTimeZone";
import { useT } from "@/i18n";
import {
  liveTVHrefOf,
  ON_NOW_MOST_SHOWN,
  onNowFilterOf,
  type OnNowSource,
} from "@/lib/homeRows/onNowSource";
import { formatCount } from "@/lib/numberFormat";
import { nextOnNowChangeMs } from "@/lib/tv/onNow";
import { cn } from "@/lib/utils";

import { HomeOnNowFrame } from "./HomeOnNowFrame";

/**
 * A Home row of what live TV has on now: the cards of the On Now page for the
 * row's favorites, collection or group, read when the row comes near the
 * screen and again when a program on it ends while it is there. A card's
 * picture tunes the channel; "See all" opens Live TV on the same channels.
 * The row is not drawn while live TV is off for the profile, nor when its
 * channels come to none or are not the profile's to see (the read answers not
 * found).
 */
export function HomeOnNowRow({
  title,
  source,
  limit,
  held = true,
  onRead,
}: {
  title: string;
  source: OnNowSource;
  /** The row's item limit: how many cards it shows. */
  limit: number;
  /** Empty cards hold the row's place until its channels are read. */
  held?: boolean;
  /** Told whether the row has cards once its channels are read. */
  onRead?: (hasCards: boolean) => void;
}) {
  const t = useT();
  const live = useLiveTVAvailable();
  // On the element that is there from the first render: the row itself is
  // not drawn until live TV is known to be on, and the observer must see it come.
  const rootRef = useRef<HTMLDivElement>(null);
  const near = useIsNearScreen(rootRef);
  const [seen, setSeen] = useState(near);
  if (near && !seen) setSeen(true);
  const row = useTVOnNowBlocks(onNowFilterOf(source), [0], {
    size: Math.min(Math.max(limit, 1), ON_NOW_MOST_SHOWN),
    enabled: seen && live.available,
  });
  // Read again as its programs end, while it has cards and is on screen.
  useRefreshAt(nextOnNowChangeMs(row.items ?? []), row.refresh, {
    enabled: (row.items?.length ?? 0) > 0 && near,
    idleMs: ON_NOW_IDLE_REFRESH_MS,
  });
  const gone =
    row.items?.length === 0 ||
    (row.isError && (isTVDisabled(row.error) || isNotFoundProblem(row.error)));
  const hasCards = gone ? false : row.items ? true : undefined;
  useEffect(() => {
    if (hasCards !== undefined) onRead?.(hasCards);
  }, [hasCards, onRead]);
  // The cards' times tick only while they are drawn and near the screen.
  const nowMs = useServerNow(undefined, { enabled: near && !gone && (row.items?.length ?? 0) > 0 });
  const { timeZone } = useTVTimeZone();
  const setFavorite = useSetTVFavorite();
  const failed = row.isError && row.items === undefined;
  const mayDraw = live.available && !gone;
  // Not drawn yet it is still laid out, with no height, for the observer to see it come.
  const drawn = mayDraw && (held || failed || row.items !== undefined);
  const toggleFavorite = (channel: TVChannel) =>
    setFavorite.mutate(
      { channelId: channel.id, favorite: !channel.favorite },
      { onError: (error) => toast.error(v2ErrorText(error, t("web.tv.favorite.saveFailed"))) },
    );

  return (
    <div ref={rootRef} className={cn(!mayDraw && "hidden", !drawn && "mb-0")}>
      {drawn ? (
        <HomeOnNowFrame
          title={title}
          seeAll={
            row.total ? (
              <Link
                to={liveTVHrefOf(source)}
                data-nav-row-end
                className="text-muted-foreground hover:text-foreground shrink-0 text-sm font-medium"
              >
                {t("web.tv.onNow.seeAll", { count: formatCount(row.total) })}
              </Link>
            ) : null
          }
          cards={(failed ? [] : row.items)?.map((item) => ({
            id: item.channel.id,
            card: (
              <OnNowCard
                item={item}
                nowMs={nowMs}
                timeZone={timeZone}
                onToggleFavorite={toggleFavorite}
              />
            ),
          }))}
        >
          {failed ? (
            <div
              role="alert"
              className="flex items-center gap-3 px-4 text-sm sm:px-6 lg:px-10 xl:px-12"
            >
              <p>{t("web.tv.onNow.loadFailed")}</p>
              <Button type="button" size="sm" variant="outline" onClick={row.refresh}>
                {t("common.retry")}
              </Button>
            </div>
          ) : null}
        </HomeOnNowFrame>
      ) : null}
    </div>
  );
}
