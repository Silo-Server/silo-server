import { useQuery } from "@tanstack/react-query";
import { useEffect, useId, useRef, useState } from "react";
import {
  adminTvScope,
  listAdminTvChannelIds,
  TV_CHANNEL_IDS_LIMIT,
  type AdminTvChannel,
  type AdminTvChannelFilter,
} from "@/api/v2/adminTv";
import { listAdminTvSources } from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  adminTvKeys,
  useAdminTvChannelPage,
  useAdminTvCollections,
  useRefreshAdminTvChannelPages,
} from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";

import { ChannelListFilters } from "./ChannelListFilters";
import { CHANNEL_LIST_CONTAINER } from "./channelListLayout";
import { ChannelListPager } from "./ChannelListPager";
import { groupKey, type GroupRef } from "./collectionContents";
import { NO_NUMBER } from "./tvText";
import { useChannelListFilter } from "./useChannelListFilter";

/** Channels offered at a time. */
const PAGE_SIZE = 50;

/** Synced groups looked through at a time. */
const GROUP_READS = 6;

type Mostly = (typeof PROGRAM_KINDS)[number];
const ANY_KIND = "any";

/** What the last press of "Add all matching" came to, when it added nothing. */
type AddAllOutcome = { cut: number } | { failed: string } | null;

/**
 * Channels to add to a collection, several at once: the server searches and
 * narrows the lineup and a page of what it keeps is shown, in channel number
 * order. Tick the ones wanted, across pages and searches, and add them; or
 * add every channel the search keeps, whose ids the server gives without a
 * channel being read. They join the collection at its end. A channel the
 * collection holds already is shown as held and cannot be ticked.
 */
export function CollectionChannelPicker({
  held,
  groups,
  leftOut,
  overflow,
  disabled,
  onAdd,
}: {
  /** The ids the collection holds already. */
  held: readonly string[];
  /** The source groups it keeps in sync, whose channels it holds too. */
  groups: readonly GroupRef[];
  /** The channels of those groups it leaves out. */
  leftOut: readonly string[];
  overflow: boolean;
  disabled: boolean;
  /**
   * Adds ids at the end of the list as it is when they arrive, which may be
   * later than the press that asked for them: the page leaves out the ones
   * the list holds by then.
   */
  onAdd: (ids: string[]) => void;
}) {
  const t = useT();
  const base = useId();
  const collections = useAdminTvCollections();
  // Where live channels are not in the build the read fails, and there is no source to pick.
  const sources = useQuery({
    queryKey: adminTvKeys.sources(adminTvScope()),
    queryFn: () => listAdminTvSources(),
    retry: false,
    staleTime: 30_000,
  });
  const listed = useChannelListFilter(collections.data, sources.data);
  const { searchSent, controls } = listed;
  const [mostly, setMostly] = useState<Mostly | null>(null);
  const filter: AdminTvChannelFilter = { ...listed.filter, ...(mostly ? { mostly } : {}) };
  const [ticked, setTicked] = useState<readonly string[]>([]);
  const [adding, setAdding] = useState(false);
  const [outcome, setOutcome] = useState<AddAllOutcome>(null);
  const refreshPages = useRefreshAdminTvChannelPages();
  const heading = useRef<HTMLHeadingElement>(null);
  // A Retry was pressed with the keyboard on it.
  const retried = useRef(false);
  const scope = JSON.stringify(filter);
  const [history, setHistory] = useState<{ scope: string; cursors: string[] }>({
    scope,
    cursors: [],
  });
  if (history.scope !== scope) setHistory({ scope, cursors: [] });
  const cursors = history.scope === scope ? history.cursors : [];
  const shown = useAdminTvChannelPage({
    ...filter,
    sort: "number",
    limit: PAGE_SIZE,
    cursor: cursors.at(-1),
  });
  // A read that failed shows nothing of the list: what an earlier read left
  // is not offered as the answer to this one.
  const data = shown.isError ? undefined : shown.data;
  const rows = data?.items ?? [];
  const matching = data?.counts.matching ?? 0;
  const nextCursor = data?.nextCursor;
  // The page on screen is the one asked for: only then is its count a promise.
  const settled = searchSent && !shown.isError && !shown.isPlaceholderData && !shown.isFetching;
  const inCollection = new Set(held);
  const synced = new Set(groups.map(groupKey));
  const out = new Set(leftOut);
  /** In the collection through a group it keeps in sync. */
  const isSynced = (channel: AdminTvChannel) =>
    channel.live?.source_group !== undefined &&
    !out.has(channel.id) &&
    synced.has(groupKey({ source_id: channel.live.source.id, group: channel.live.source_group }));
  // What is ticked and not added since.
  const chosen = ticked.filter((id) => !inCollection.has(id));
  // Spend ticks only after the collection accepted the addition.
  if (chosen.length !== ticked.length) setTicked(chosen);
  const selectionTooLarge = held.length + chosen.length > TV_CHANNEL_IDS_LIMIT;
  const tooMany = (found: number) =>
    t("web.admin.tv.builder.collection.addAllTooMany", {
      count_text: formatCount(found),
      limit_text: formatCount(TV_CHANNEL_IDS_LIMIT),
    });
  // More than one read of ids carries: said beside the button that is off for it.
  const overLimit = settled && matching > TV_CHANNEL_IDS_LIMIT;
  // What the last press came to, in words. A search cut by the limit is
  // not said again beside the same words under the button.
  let said = "";
  if (outcome && "failed" in outcome) said = outcome.failed;
  else if (outcome && !overLimit) said = tooMany(outcome.cut);

  // What an earlier press came to is no longer what the list is about.
  const add = (ids: string[]) => {
    onAdd(ids);
    setOutcome(null);
  };
  // The read of ids on its way, if any. It is for the search, and the list,
  // it was asked under: another search (from the first key typed of it), or
  // the picker closed, and its answer is dropped. What the press before came to goes
  // with it.
  const asking = useRef<AbortController | null>(null);
  const forget = () => {
    setOutcome(null);
    if (!asking.current) return;
    asking.current.abort();
    asking.current = null;
    setAdding(false);
  };
  useEffect(() => forget, [scope, disabled]);
  // The keyboard was on a Retry that is gone now that the list is back:
  // it is put on the list's heading, unless it went somewhere meanwhile.
  useEffect(() => {
    if (!retried.current || !settled) return;
    retried.current = false;
    const active = document.activeElement;
    if (active === null || active === document.body) heading.current?.focus();
  }, [settled]);
  /** Every channel the search keeps: the server gives their ids, in number order. */
  async function addAll() {
    const asked = new AbortController();
    asking.current?.abort();
    asking.current = asked;
    setAdding(true);
    setOutcome(null);
    try {
      const found = await listAdminTvChannelIds(filter, undefined, asked.signal);
      if (asked.signal.aborted) return;
      // The limit cut the ids: a part of the search is not what was asked for.
      if (found.matching > found.ids.length) {
        setOutcome({ cut: found.matching });
        return;
      }
      // One it has through a synced group is not made its own as well,
      // unless it is ticked by itself: the same search, in each such group,
      // says which those are.
      const through = new Set<string>();
      const searched = groups.filter(
        (group) =>
          filter.kind !== "scheduled" &&
          (!filter.source_id || filter.source_id === group.source_id) &&
          (!filter.source_group || filter.source_group === group.group),
      );
      for (let at = 0; at < searched.length; at += GROUP_READS) {
        const answers = await Promise.all(
          searched
            .slice(at, at + GROUP_READS)
            .map((group) =>
              listAdminTvChannelIds(
                { ...filter, source_id: group.source_id, source_group: group.group },
                undefined,
                asked.signal,
              ),
            ),
        );
        if (asked.signal.aborted) return;
        for (const id of answers.flatMap((answer) => answer.ids)) if (!out.has(id)) through.add(id);
      }
      add(found.ids.filter((id) => !through.has(id)));
    } catch (err) {
      if (!asked.signal.aborted)
        setOutcome({ failed: readableErrorText(err, t("web.admin.tv.common.actionFailed")) });
    } finally {
      if (asking.current === asked) {
        asking.current = null;
        setAdding(false);
      }
    }
  }

  return (
    <section aria-labelledby={`${base}-heading`} className="grid min-w-0 content-start gap-3">
      <h3
        ref={heading}
        id={`${base}-heading`}
        tabIndex={-1}
        className="text-[0.90625rem] font-semibold outline-none"
      >
        {t("web.admin.tv.builder.collection.addTitle", {
          count: matching,
          count_text: formatCount(matching),
        })}
      </h3>
      <div className={CHANNEL_LIST_CONTAINER}>
        <ChannelListFilters
          {...controls}
          searchLabel={t("web.admin.tv.builder.collection.addSearch")}
          onSearch={(text) => {
            controls.onSearch(text);
            // Another search is being typed: ids on their way are of the one before.
            forget();
          }}
          extra={
            <Select
              value={mostly ?? ANY_KIND}
              onValueChange={(next) => setMostly(next === ANY_KIND ? null : (next as Mostly))}
            >
              <SelectTrigger
                aria-label={t("web.admin.tv.collections.contents.mostly")}
                className="max-w-full"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent className={TOUCH_TARGETS}>
                <SelectItem value={ANY_KIND}>
                  {t("web.admin.tv.collections.contents.anyKind")}
                </SelectItem>
                {PROGRAM_KINDS.map((kind) => (
                  <SelectItem key={kind} value={kind}>
                    {t("web.admin.tv.collections.contents.mostlyKind", {
                      kind: t(`web.tv.kind.${kind}`),
                    })}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          }
        />
      </div>
      {mostly ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.tv.collections.contents.mostlyHelp")}
        </p>
      ) : null}
      <div className="flex flex-wrap gap-2">
        <Button
          type="button"
          size="sm"
          disabled={disabled || selectionTooLarge || chosen.length === 0}
          onClick={() => add(chosen)}
        >
          {t("web.admin.tv.builder.collection.addSelected", {
            count: chosen.length,
            count_text: formatCount(chosen.length),
          })}
        </Button>
        <Button
          type="button"
          size="sm"
          variant="outline"
          // Only of the list on screen, and no more than one read of ids carries.
          disabled={
            disabled || adding || !settled || matching === 0 || matching > TV_CHANNEL_IDS_LIMIT
          }
          aria-describedby={overLimit ? `${base}-limit` : undefined}
          onClick={() => void addAll()}
        >
          {t("web.admin.tv.builder.collection.addAll", {
            count: matching,
            count_text: formatCount(matching),
          })}
        </Button>
      </div>
      {overflow || selectionTooLarge ? (
        <p role="alert" className="text-destructive text-sm">
          {t("web.admin.tv.collections.channelLimit", { limit: formatCount(TV_CHANNEL_IDS_LIMIT) })}
        </p>
      ) : null}
      {overLimit ? (
        <p id={`${base}-limit`} className="text-muted-foreground text-sm">
          {tooMany(matching)}
        </p>
      ) : null}
      {said ? (
        <p role="alert" className="text-destructive text-sm">
          {said}
        </p>
      ) : null}
      {shown.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {readableErrorText(shown.error, t("web.admin.tv.channels.loadFailed"))}
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={(event) => {
              retried.current = document.activeElement === event.currentTarget;
              if (cursors.length === 0) {
                void shown.refetch();
                return;
              }
              // A later page failed, perhaps for its cursor: the search is
              // read again from its first page, on the server. The first
              // page this list holds carries the cursor that failed.
              setHistory({ scope, cursors: [] });
              void refreshPages();
            }}
          >
            {t("common.retry")}
          </Button>
        </div>
      ) : !data ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.admin.tv.channels.loading")}
        </p>
      ) : rows.length === 0 ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.admin.tv.channels.noMatches")}
        </p>
      ) : (
        <ul
          aria-label={t("web.admin.tv.builder.collection.addList")}
          aria-busy={!settled}
          className="border-border divide-border/60 max-h-80 divide-y overflow-y-auto rounded-xl border"
        >
          {rows.map((channel) => {
            const mine = inCollection.has(channel.id);
            return (
              <li key={channel.id}>
                <label
                  className={
                    "flex min-h-11 items-center gap-3 px-3 py-2 " +
                    (mine ? "opacity-60" : "hover:bg-surface-hover cursor-pointer")
                  }
                >
                  <input
                    type="checkbox"
                    className="accent-primary size-4 shrink-0"
                    disabled={disabled || mine}
                    checked={mine || ticked.includes(channel.id)}
                    onChange={(event) => {
                      const on = event.target.checked;
                      setTicked((now) =>
                        on ? [...now, channel.id] : now.filter((id) => id !== channel.id),
                      );
                    }}
                  />
                  <ChannelBadge channel={channel} size="sm" />
                  <span className="text-muted-foreground w-9 shrink-0 text-xs tabular-nums">
                    {channel.number ?? NO_NUMBER}
                  </span>
                  <span dir="auto" className="min-w-0 flex-1 truncate text-sm font-medium">
                    {channel.name}
                  </span>
                  {mine ? (
                    <Badge variant="outline">{t("web.admin.tv.builder.collection.addHeld")}</Badge>
                  ) : isSynced(channel) ? (
                    <Badge variant="outline">{t("web.admin.tv.collections.contents.synced")}</Badge>
                  ) : (
                    <Badge variant={channel.enabled ? "secondary" : "outline"}>
                      {channel.enabled
                        ? t("web.admin.tv.channels.state.on")
                        : t("web.admin.tv.channels.state.off")}
                    </Badge>
                  )}
                </label>
              </li>
            );
          })}
        </ul>
      )}
      {!shown.isError && (cursors.length > 0 || nextCursor) ? (
        <ChannelListPager
          page={cursors.length + 1}
          pages={Math.max(cursors.length + 1, Math.ceil(matching / PAGE_SIZE))}
          settled={settled}
          label={t("web.admin.tv.builder.collection.addPager")}
          onPrevious={() => setHistory({ scope, cursors: cursors.slice(0, -1) })}
          // A page shown while the next loads has the cursor of its own
          // filters, which the server refuses with others; and a page being
          // read again (after a Retry, a save) may hold a cursor the server
          // no longer takes. Its next page waits for the answer.
          onNext={
            nextCursor && !shown.isPlaceholderData && !shown.isFetching
              ? () => setHistory({ scope, cursors: [...cursors, nextCursor] })
              : undefined
          }
        />
      ) : null}
    </section>
  );
}
