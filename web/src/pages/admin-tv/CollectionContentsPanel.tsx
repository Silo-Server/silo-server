import { useEffect, useId, useRef, useState } from "react";
import { ChevronDown, Folder, Plus, RefreshCw, TriangleAlert, X } from "lucide-react";
import { Link } from "react-router";

import { listAdminTvChannelIds, TV_CHANNEL_IDS_LIMIT } from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { SEPARATOR } from "@/components/tv/channelName";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useAdminTvChannelsById, useAdminTvSources } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { ChannelListPager } from "./ChannelListPager";
import { COLLECTION_PAGE_SIZE, CollectionChannelList } from "./CollectionChannelList";
import {
  groupKey,
  withLeftOut,
  withoutGroup,
  type CollectionContents,
  type ContentGroup,
} from "./collectionContents";
import { SyncedGroupChannels } from "./SyncedGroupChannels";
import { NO_NUMBER } from "./tvText";
import { useSingleFlight } from "./useGuardedEditor";

type Edit = (change: (now: CollectionContents) => CollectionContents) => void;

/** One synced group: where it comes from, how much it gives, and what can be done with it. */
function GroupRow({
  group,
  sourceName,
  contents,
  draft,
  disabled,
  onEdit,
  onChanged,
}: {
  group: ContentGroup;
  sourceName: string | undefined;
  contents: CollectionContents;
  draft: number;
  disabled: boolean;
  onEdit: Edit;
  /** The row is gone: says what happened to it, and takes the keyboard. */
  onChanged: (said: string) => void;
}) {
  const t = useT();
  const id = useId();
  const [open, setOpen] = useState(false);
  const [error, setError] = useState("");
  const reading = useSingleFlight();
  const missing = group.state !== "following";
  const off = disabled || reading.pending;

  // A read of the group's channels is for the contents it was asked under: a
  // save, a discard or a reload in the meantime, and it changes nothing.
  const asking = useRef<AbortController | null>(null);
  useEffect(() => () => asking.current?.abort(), [draft, disabled]);

  /** Ends the sync, keeping the channels as the collection's own or not. */
  const end = (keep: boolean) =>
    reading.run(async () => {
      setError("");
      const asked = new AbortController();
      asking.current = asked;
      let ids: string[] = [];
      if (!missing && (keep || contents.leftOut.length > 0)) {
        try {
          const found = await listAdminTvChannelIds(
            // Taken out, none of its channels is left out of anything any more,
            // off or not.
            {
              source_id: group.source_id,
              source_group: group.group,
              ...(keep ? { enabled: true, listed: true } : {}),
            },
            undefined,
            asked.signal,
          );
          if (asked.signal.aborted) return;
          // Refused before the edit, which would change nothing and not say so.
          const out = new Set(contents.leftOut);
          const own = new Set([...contents.channelIds, ...found.ids.filter((id) => !out.has(id))]);
          if (keep && (found.matching > found.ids.length || own.size > TV_CHANNEL_IDS_LIMIT)) {
            setError(
              t("web.admin.tv.collections.contents.stopTooMany", {
                count_text: formatCount(found.matching),
              }),
            );
            return;
          }
          ids = found.ids;
        } catch (err) {
          if (asked.signal.aborted) return;
          setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
          return;
        }
      }
      onEdit((now) => withoutGroup(now, group, ids, keep));
      onChanged(
        t(
          keep
            ? "web.admin.tv.collections.contents.stopped"
            : "web.admin.tv.collections.contents.groupRemoved",
          { group: group.group },
        ),
      );
    });

  const from = sourceName ?? t("web.admin.tv.collections.contents.sourceDeleted");
  const facts = [
    t("web.admin.tv.collections.card.channels", {
      count: group.channel_count,
      count_text: formatCount(group.channel_count),
    }),
    ...(group.left_out_count > 0
      ? [
          t("web.admin.tv.collections.contents.leftOutCount", {
            count: group.left_out_count,
            count_text: formatCount(group.left_out_count),
          }),
        ]
      : []),
  ];
  return (
    <li className="px-3 py-2.5">
      <div className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-3 gap-y-2 sm:grid-cols-[auto_minmax(0,1fr)_auto_auto]">
        <span className="text-muted-foreground grid size-7 place-items-center" aria-hidden="true">
          {missing ? <TriangleAlert className="size-4" /> : <Folder className="size-4" />}
        </span>
        <div className="min-w-0">
          <p className="truncate text-sm font-medium">
            <bdi>{group.group}</bdi>
          </p>
          <p className="text-muted-foreground text-xs wrap-anywhere">
            <bdi>{from}</bdi>
            {SEPARATOR}
            {facts.join(SEPARATOR)}
          </p>
        </div>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={off}
              aria-label={t("web.admin.tv.collections.contents.syncMenu", { group: group.group })}
              className="max-sm:order-last max-sm:col-start-2 max-sm:justify-self-start"
            >
              <RefreshCw aria-hidden="true" />
              {t("web.admin.tv.collections.contents.keptInSync")}
              <ChevronDown aria-hidden="true" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className={`${TOUCH_TARGETS} w-72`}>
            {missing ? null : (
              <DropdownMenuItem onSelect={() => setOpen(!open)}>
                {open
                  ? t("web.admin.tv.collections.contents.hideChannels")
                  : t("web.admin.tv.collections.contents.showChannels")}
              </DropdownMenuItem>
            )}
            {missing ? null : (
              <DropdownMenuItem onSelect={() => void end(true)}>
                <span className="min-w-0">
                  {t("web.admin.tv.collections.contents.stop")}
                  <span className="text-muted-foreground block text-xs">
                    {t("web.admin.tv.collections.contents.stopHelp")}
                  </span>
                </span>
              </DropdownMenuItem>
            )}
            {group.state === "source_missing" ? (
              <DropdownMenuItem onSelect={() => void end(false)}>
                {t("web.admin.tv.collections.contents.removeGroup")}
              </DropdownMenuItem>
            ) : (
              <DropdownMenuItem asChild>
                <Link to={`/admin/live/sources/${encodeURIComponent(group.source_id)}`}>
                  {t("web.admin.tv.collections.link.openSource")}
                </Link>
              </DropdownMenuItem>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
        <Button
          type="button"
          size="icon-sm"
          variant="ghost"
          disabled={off}
          aria-label={t("web.admin.tv.collections.contents.removeNamed", { group: group.group })}
          onClick={() => void end(false)}
        >
          <X aria-hidden="true" />
        </Button>
      </div>
      {missing ? (
        <p role="alert" className="text-destructive ms-10 mt-1 text-xs">
          {group.state === "group_missing"
            ? t("web.admin.tv.collections.contents.groupMissing")
            : t("web.admin.tv.collections.contents.sourceMissing")}
        </p>
      ) : null}
      {error ? (
        <p role="alert" className="text-destructive ms-10 mt-1 text-xs">
          {error}
        </p>
      ) : null}
      {open && !missing ? (
        <div id={`${id}-channels`} className="ms-10 mt-2">
          <SyncedGroupChannels
            group={group}
            own={contents.channelIds}
            leftOut={contents.leftOut}
            disabled={off}
            onLeaveOut={(channel, out) => onEdit((now) => withLeftOut(now, channel, group, out))}
          />
        </div>
      ) : null}
    </li>
  );
}

/** The channels left out of the synced groups, a page at a time, each to put back. */
function LeftOutList({
  contents,
  disabled,
  onEdit,
}: {
  contents: CollectionContents;
  disabled: boolean;
  onEdit: Edit;
}) {
  const t = useT();
  const [wanted, setPage] = useState(0);
  const pages = Math.max(1, Math.ceil(contents.leftOut.length / COLLECTION_PAGE_SIZE));
  const page = Math.min(wanted, pages - 1);
  const ids = contents.leftOut.slice(
    page * COLLECTION_PAGE_SIZE,
    (page + 1) * COLLECTION_PAGE_SIZE,
  );
  const read = useAdminTvChannelsById(ids);
  return (
    <>
      <ul
        aria-label={t("web.admin.tv.collections.contents.leftOut")}
        className="border-border divide-border/60 divide-y rounded-xl border"
      >
        {ids.map((id) => {
          const channel = read.data?.get(id);
          const live = channel?.live;
          const from =
            live?.source_group !== undefined
              ? { source_id: live.source.id, group: live.source_group }
              : undefined;
          const name =
            channel?.name ??
            (read.data && !read.isPlaceholderData
              ? t("web.admin.tv.collections.channels.missing", { id })
              : t("web.admin.tv.channels.loadingOne"));
          return (
            <li key={id} className="flex items-center gap-3 px-3 py-2">
              {channel ? <ChannelBadge channel={channel} size="sm" /> : null}
              <div className="min-w-0 flex-1">
                <p className="truncate text-sm font-medium">
                  <bdi>{name}</bdi>
                </p>
                {channel ? (
                  <p className="text-muted-foreground text-xs">
                    {from
                      ? t("web.admin.tv.collections.contents.fromGroup", {
                          group: from.group,
                          number: channel.number ?? NO_NUMBER,
                        })
                      : (channel.number ?? NO_NUMBER)}
                  </p>
                ) : null}
              </div>
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={disabled}
                aria-label={t("web.admin.tv.collections.contents.putBackNamed", { name })}
                onClick={() => onEdit((now) => withLeftOut(now, id, from, false))}
              >
                {t("web.admin.tv.collections.contents.putBack")}
              </Button>
            </li>
          );
        })}
      </ul>
      {pages > 1 ? (
        <ChannelListPager
          page={page + 1}
          pages={pages}
          settled={!read.isPlaceholderData}
          label={t("web.admin.tv.collections.contents.leftOutPager")}
          onPrevious={() => setPage(page - 1)}
          onNext={page < pages - 1 ? () => setPage(page + 1) : undefined}
        />
      ) : null}
    </>
  );
}

/** A part of the panel: its name, how much is in it, and a line on what it is. */
function PartHeading({ id, title, facts }: { id: string; title: string; facts: string }) {
  return (
    <h3 id={id} tabIndex={-1} className="text-sm font-semibold outline-none">
      {title} <span className="text-muted-foreground ms-1.5 inline-block font-normal">{facts}</span>
    </h3>
  );
}

/**
 * What a collection holds, by how it got there: the source groups it keeps
 * in sync, the channels added by hand, in their own order, and the ones left
 * out of its groups. Nothing here is written until the page is saved.
 */
export function CollectionContentsPanel({
  contents,
  draft,
  manual,
  disabled,
  headingId,
  onEdit,
  onAdd,
  onMissing,
}: {
  contents: CollectionContents;
  /** Which contents these are (useContentsDraft). */
  draft: number;
  /** The collection shows its own channels in the order given here. */
  manual: boolean;
  disabled: boolean;
  headingId: string;
  onEdit: Edit;
  onAdd: () => void;
  onMissing: (ids: string[]) => void;
}) {
  const t = useT();
  const id = useId();
  const sources = useAdminTvSources({ everyMs: false });
  const nameOf = (source: string) => sources.data?.find((row) => row.id === source)?.name;
  const [said, setSaid] = useState("");
  const { channelIds, groups, leftOut } = contents;
  const empty = channelIds.length === 0 && groups.length === 0;
  return (
    <>
      <p role="status" className="sr-only">
        {said}
      </p>
      {empty ? (
        <div className="flex flex-col items-start gap-3">
          <p className="text-muted-foreground text-sm">
            {t("web.admin.tv.collections.contents.empty")}
          </p>
          <Button type="button" disabled={disabled} onClick={onAdd}>
            <Plus aria-hidden="true" />
            {t("web.admin.tv.collections.contents.addLong")}
          </Button>
        </div>
      ) : null}
      {groups.length > 0 ? (
        <section aria-labelledby={`${id}-synced`} className="space-y-2">
          <PartHeading
            id={`${id}-synced`}
            title={t("web.admin.tv.collections.contents.synced")}
            facts={`${formatCount(groups.length)}${SEPARATOR}${t("web.admin.tv.collections.contents.syncedHelp")}`}
          />
          <ul className="border-border divide-border/60 divide-y rounded-xl border">
            {groups.map((group) => (
              <GroupRow
                key={groupKey(group)}
                group={group}
                sourceName={
                  nameOf(group.source_id) ??
                  // Not read yet is not deleted.
                  (group.state === "source_missing" ? undefined : t("common.loading"))
                }
                contents={contents}
                draft={draft}
                disabled={disabled}
                onEdit={onEdit}
                onChanged={(text) => {
                  setSaid(text);
                  document.getElementById(headingId)?.focus();
                }}
              />
            ))}
          </ul>
        </section>
      ) : null}
      {channelIds.length > 0 ? (
        <section aria-labelledby={`${id}-own`} className="space-y-2">
          <PartHeading
            id={`${id}-own`}
            title={t("web.admin.tv.collections.contents.own")}
            facts={
              manual
                ? formatCount(channelIds.length)
                : `${formatCount(channelIds.length)}${SEPARATOR}${t("web.admin.tv.collections.contents.ownSorted")}`
            }
          />
          <CollectionChannelList
            ids={channelIds}
            disabled={disabled}
            onChange={(next) => onEdit((now) => ({ ...now, channelIds: next }))}
            onMissing={onMissing}
          />
        </section>
      ) : null}
      {leftOut.length > 0 ? (
        <section aria-labelledby={`${id}-out`} className="space-y-2">
          <PartHeading
            id={`${id}-out`}
            title={t("web.admin.tv.collections.contents.leftOut")}
            facts={formatCount(leftOut.length)}
          />
          <LeftOutList contents={contents} disabled={disabled} onEdit={onEdit} />
        </section>
      ) : null}
    </>
  );
}
