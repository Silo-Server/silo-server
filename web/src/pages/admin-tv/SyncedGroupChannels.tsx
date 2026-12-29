import { useState } from "react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

import { ChannelListPager } from "./ChannelListPager";
import type { GroupRef } from "./collectionContents";
import { useAdminTvSourceChannelPage } from "./live/liveQueries";
import { NO_NUMBER } from "./tvText";

/** Channels of a group shown at a time. */
const PAGE_SIZE = 50;

/**
 * The channels a synced group has now: the source's switched-on channels in
 * it, a page at a time, each to leave out of the collection or put back. A
 * group can hold tens of thousands, which the collection's read does not
 * carry.
 */
export function SyncedGroupChannels({
  group,
  own,
  leftOut,
  disabled,
  onLeaveOut,
}: {
  group: GroupRef;
  /** The collection's own channels: they stay whatever the group does. */
  own: readonly string[];
  leftOut: readonly string[];
  disabled: boolean;
  onLeaveOut: (id: string, out: boolean) => void;
}) {
  const t = useT();
  const [cursors, setCursors] = useState<string[]>([]);
  const page = useAdminTvSourceChannelPage(group.source_id, {
    group: group.group,
    enabled: true,
    present: true,
    limit: PAGE_SIZE,
    cursor: cursors.at(-1),
  });
  const nextCursor = page.data?.nextCursor;
  const mine = new Set(own);
  const out = new Set(leftOut);
  if (page.isError)
    return (
      <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
        {t("web.admin.tv.channels.loadFailed")}
        <Button type="button" size="sm" variant="outline" onClick={() => void page.refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  if (!page.data)
    return (
      <p role="status" className="text-muted-foreground text-sm">
        {t("web.admin.tv.channels.loading")}
      </p>
    );
  if (page.data.items.length === 0)
    return (
      <p className="text-muted-foreground text-sm">
        {t("web.admin.tv.collections.contents.groupEmpty")}
      </p>
    );
  return (
    <div className="space-y-2">
      <ul
        aria-label={t("web.admin.tv.collections.contents.groupChannels", { group: group.group })}
        className="divide-border/60 max-h-80 divide-y overflow-y-auto"
      >
        {page.data.items.map((channel) => {
          const isOut = out.has(channel.channel_id);
          return (
            <li key={channel.channel_id} className="flex min-h-11 items-center gap-2 py-1">
              <span className="text-muted-foreground w-10 shrink-0 text-xs tabular-nums">
                {channel.number ?? NO_NUMBER}
              </span>
              <span
                dir="auto"
                className={
                  "min-w-0 flex-1 truncate text-sm" + (isOut ? " text-muted-foreground" : "")
                }
              >
                {channel.name}
              </span>
              {mine.has(channel.channel_id) ? (
                <Badge variant="outline">{t("web.admin.tv.collections.contents.own")}</Badge>
              ) : (
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={disabled}
                  aria-label={t(
                    isOut
                      ? "web.admin.tv.collections.contents.putBackNamed"
                      : "web.admin.tv.collections.contents.leaveOutNamed",
                    { name: channel.name },
                  )}
                  onClick={() => onLeaveOut(channel.channel_id, !isOut)}
                >
                  {isOut
                    ? t("web.admin.tv.collections.contents.putBack")
                    : t("web.admin.tv.collections.contents.leaveOut")}
                </Button>
              )}
            </li>
          );
        })}
      </ul>
      {cursors.length > 0 || nextCursor ? (
        <ChannelListPager
          page={cursors.length + 1}
          settled={!page.isPlaceholderData}
          label={t("web.admin.tv.collections.contents.groupPager", { group: group.group })}
          onPrevious={() => setCursors(cursors.slice(0, -1))}
          // A page shown while the next loads has the cursor of its own query.
          onNext={
            nextCursor && !page.isPlaceholderData
              ? () => setCursors([...cursors, nextCursor])
              : undefined
          }
        />
      ) : null}
    </div>
  );
}
