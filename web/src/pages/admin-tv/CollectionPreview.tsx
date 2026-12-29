import { useId } from "react";

import type { AdminTvCollection } from "@/api/v2/adminTv";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { SEPARATOR } from "@/components/tv/channelName";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";

import type { CollectionContents } from "./collectionContents";
import type { CollectionOrder } from "./tvDrafts";
import { NO_NUMBER } from "./tvText";
import { useCollectionPreview } from "./useCollectionPreview";

/** The start of the collection as viewers see it, with the page's edits, before they are saved. */
export function CollectionPreview({
  collection,
  contents,
  order,
  edited,
}: {
  collection: AdminTvCollection;
  contents: CollectionContents;
  order: CollectionOrder;
  /** What it holds was changed on the page: how many channels that makes is not known. */
  edited: boolean;
}) {
  const t = useT();
  const headingId = useId();
  const read = useCollectionPreview(collection, contents, order);
  return (
    <section
      aria-labelledby={headingId}
      aria-busy={read.isPlaceholderData || read.isPending}
      className="border-border bg-popover z-20 grid min-w-0 grid-cols-[minmax(0,1fr)] gap-2.5 rounded-2xl border p-3 shadow-lg sm:px-4 lg:sticky lg:top-2 [@media(max-height:640px)]:static"
    >
      <div className="flex flex-wrap items-baseline gap-x-3 gap-y-0.5">
        <h2 id={headingId} className="text-base font-semibold">
          {t("web.admin.tv.collections.preview.title")}
        </h2>
        <p className="text-muted-foreground text-xs">
          {edited
            ? t("web.admin.tv.collections.preview.edited")
            : [
                t("web.admin.tv.collections.card.channels", {
                  count: collection.channel_count,
                  count_text: formatCount(collection.channel_count),
                }),
                t("web.admin.tv.collections.preview.asSeen"),
              ].join(SEPARATOR)}
        </p>
      </div>
      {read.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {t("web.admin.tv.collections.preview.failed")}
          <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : !read.data ? (
        <p role="status" className="text-muted-foreground min-h-20 text-sm">
          {t("web.admin.tv.channels.loading")}
        </p>
      ) : read.data.length === 0 ? (
        <p className="text-muted-foreground min-h-20 text-sm">
          {t("web.admin.tv.collections.preview.empty")}
        </p>
      ) : (
        <ul
          aria-labelledby={headingId}
          // Scrolls sideways, so the keyboard can reach it.
          tabIndex={0}
          className="sidebar-scroll focus-visible:ring-ring/50 flex gap-2 overflow-x-auto rounded-xl outline-none focus-visible:ring-[3px]"
        >
          {read.data.map((channel) => (
            <li
              key={channel.id}
              className="border-border w-28 shrink-0 space-y-1 rounded-xl border p-2.5 sm:w-32"
            >
              <ChannelBadge channel={channel} size="sm" className="w-9" />
              <p className="truncate text-sm font-medium">
                <bdi>{channel.name}</bdi>
              </p>
              <p className="text-muted-foreground text-xs tabular-nums">
                {channel.number ?? NO_NUMBER}
              </p>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
