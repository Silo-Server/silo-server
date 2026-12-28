import { useEffect, useRef, useState, type ComponentProps } from "react";
import { ArrowUpDown, CalendarDays, Tv } from "lucide-react";
import { Link, useLocation, useNavigate } from "react-router";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";

import {
  adminTvScope,
  bulkUpdateAdminTvChannels,
  captureAdminTvAuthority,
  duplicateAdminTvChannel,
  getAdminTvChannelNumbers,
  getLastAdminTvChannelSwitch,
  isTvEditConflict,
  isTvLimitReached,
  listAdminTvChannelIds,
  listAdminTvChannelPage,
  switchAdminTvChannels,
  TV_BULK_EDIT_LIMIT,
  type AdminTvChannel,
  type AdminTvWarning,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import {
  adminTvKeys,
  useAdminTvChannelPage,
  useAdminTvCollections,
  useAdminTvSettings,
  useAdminTvSources,
  useInvalidateAdminTv,
  useRefreshAdminTvChannelPages,
} from "@/hooks/queries/admin/tv";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useT } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { LIVE_PATH } from "@/lib/tv/paths";
import { cn } from "@/lib/utils";
import { formatCount } from "@/lib/numberFormat";

import { AddToCollectionDialog } from "./AddToCollectionDialog";
import { ChannelBulkBar } from "./ChannelBulkBar";
import { ChannelsDeleteConfirm } from "./ChannelsDeleteConfirm";
import { ChannelsOffNotices } from "./ChannelsOffNotices";
import { switchFailureText } from "./channelSwitchText";
import { ChannelListFilters } from "./ChannelListFilters";
import { ChannelListPager } from "./ChannelListPager";
import { CHANNEL_LIST_CONTAINER } from "./channelListLayout";
import { ChannelRow, ChannelTable } from "./ChannelListRow";
import { ChannelNumbersDialog, type NumberingRequest } from "./ChannelNumbersDialog";
import { ArrangedChannelRow, ArrangeList, type Dropped } from "./ArrangeList";
import { PlacingBar } from "./PlacingBar";
import { useDeleteChannels } from "./useDeleteChannels";
import { useMoveChannels } from "./useMoveChannels";
import { showsShared, useWarnSharedNumbers } from "./useWarnSharedNumbers";
import {
  bulkEnabledItems,
  byNumber,
  SORT_PARAM,
  staysDeleted,
  type ChannelSort,
} from "./channelList";
import { ChannelsOffConfirm, LiveFailingNotice } from "./live/LiveNotices";
import { isNotInBuild, counted } from "./live/liveText";
import { explainRefusedSwitch, useAsksBeforeOff } from "./live/turnOff";
import { useChannelSetup } from "./useChannelSetup";
import { useLineupPrograms } from "./useLineupPrograms";
import { TvWarnings } from "./tvPresentation";
import { useChannelListFilter } from "./useChannelListFilter";
import { useSingleFlight } from "./useGuardedEditor";

/**
 * Rows a page. The list is paged, not one long scroll: a page is one read
 * of what is shown, the rows keep their places for the keyboard and for
 * what is selected, and the pages are the server's own.
 */
const PAGE_SIZE = 50;

export default function AdminTvChannels() {
  useAuth();
  // Asked for those that share a number from this page itself, it starts over with them.
  const { key, state } = useLocation();
  return <ChannelsPage key={`${adminTvScope()}:${showsShared(state) ? key : ""}`} />;
}

function ChannelsPage() {
  const t = useT();
  const label = t("web.tv.title");
  useDocumentTitle(t("web.admin.tv.channels.title"));
  const collections = useAdminTvCollections();
  const settings = useAdminTvSettings();
  const invalidate = useInvalidateAdminTv();
  const refreshPages = useRefreshAdminTvChannelPages();
  const [authority] = useState(captureAdminTvAuthority);
  // The live sources, to narrow the list to one. Where live channels are not
  // in the build the read fails and the list is simply not narrowed by them.
  const sources = useAdminTvSources({ everyMs: false });

  const [sort, setSort] = useState<ChannelSort>("number");
  // Rows can be dragged to another place: only in the order of their numbers.
  const [arranging, setArranging] = useState(false);
  const warnShared = useWarnSharedNumbers();
  const navigate = useNavigate();
  const { filter, origin, searchSent, showWhole, controls } = useChannelListFilter(
    collections.data,
    sources.data,
    showsShared(useLocation().state) ? "shared" : "on",
  );
  // What is selected as a whole belongs to the filter; a cursor to the filter and the sort.
  const filterScope = JSON.stringify(filter);
  const scope = `${filterScope} ${sort}`;
  const [history, setHistory] = useState<{ scope: string; cursors: string[] }>({
    scope,
    cursors: [],
  });
  // A filter or sort come back to starts from its first page: the cursors
  // it had are of a list that may have moved since.
  if (history.scope !== scope) setHistory({ scope, cursors: [] });
  const cursors = history.scope === scope ? history.cursors : [];
  const shown = useAdminTvChannelPage({
    ...filter,
    sort: SORT_PARAM[sort],
    limit: PAGE_SIZE,
    cursor: cursors.at(-1),
  });
  const rows = shown.data?.items ?? [];
  const airingOf = useLineupPrograms(rows, settings.data?.value, authority, filter, sort);
  const nextCursor = shown.data?.nextCursor;
  const counts = shown.data?.counts;
  const matching = counts?.matching ?? 0;
  // The list on screen is the one asked for: the search typed has been sent
  // and its answer is what is shown, not the list before it. Only then may
  // the whole of it be chosen or acted on, since its count is the promise.
  const settled = searchSent && !shown.isPlaceholderData && !shown.isFetching;
  // A later page that has emptied (its channels were switched away or
  // deleted) is not a place to be left: back to the first.
  useEffect(() => {
    if (settled && shown.data && rows.length === 0 && cursors.length > 0)
      setHistory({ scope, cursors: [] });
  }, [settled, shown.data, rows.length, cursors.length, scope]);

  const numbers = useQuery({
    // Asked again when the lineup's size changes; any write here asks again too.
    queryKey: [...adminTvKeys.all(), "numbers", "", counts?.total ?? -1],
    // Once the lineup's size is known: before that there is nothing to key it by.
    enabled: counts !== undefined,
    queryFn: ({ signal }) =>
      getAdminTvChannelNumbers(undefined, { signal, profileContext: authority }),
    staleTime: 10_000,
    retry: false,
  });
  // Channels chosen one by one, as their rows were when chosen: they stay
  // chosen while another page or search is shown.
  const [chosen, setChosen] = useState<ReadonlyMap<string, AdminTvChannel>>(new Map());
  // Every channel the filter keeps, chosen as that: acted on by the server, by the filter.
  // Its count is the list's own, as it is now: what is shown as chosen is
  // what the server is asked for, and it refuses if that is no longer so.
  const [whole, setWhole] = useState<string | null>(null);
  // It belongs to the filter it was chosen under and goes with it: a filter
  // come back to, or a search typed and cleared, does not bring it back.
  if (whole !== null && (whole !== filterScope || !searchSent)) setWhole(null);
  const wholeNow = whole === filterScope && searchSent;
  // What turning off is asked about: the channels picked, or all the filter
  // keeps. Null while nothing is. A question about all goes with that choice.
  const [askingOff, setAskingOff] = useState<{ ids?: string[]; error?: string } | null>(null);
  if (askingOff && !askingOff.ids && !(wholeNow && matching > 0)) setAskingOff(null);
  // What the last switch of a whole list did, from the activity log: there
  // after a reload, and after a request that timed out before its answer.
  const lastSwitch = useQuery({
    queryKey: [...adminTvKeys.all(), "lastSwitch"],
    queryFn: ({ signal }) => getLastAdminTvChannelSwitch(authority, signal),
    retry: false,
    staleTime: 30_000,
  });
  const [collecting, setCollecting] = useState(false);
  // One bulk action at a time: a second press while one runs does nothing.
  const action = useSingleFlight();
  const deciding = useSingleFlight();
  const asksBeforeOff = useAsksBeforeOff();
  const working = action.pending || deciding.pending;
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [warnings, setWarnings] = useState<AdminTvWarning[]>([]);

  const setup = useChannelSetup(!isNotInBuild(sources.error), setWarnings);
  const isChosen = (channel: AdminTvChannel) => wholeNow || chosen.has(channel.id);
  const chosenCount = wholeNow ? matching : chosen.size;
  const pageChosen = rows.filter(isChosen).length;
  // Chosen channels on another page or outside this search: bulk actions still take them.
  const elsewhere = wholeNow ? 0 : chosen.size - pageChosen;
  // Offered only for channels that stay away. Of a whole filter only the scheduled are known to.
  const canDelete = wholeNow ? origin === "scheduled" : [...chosen.values()].every(staysDeleted);
  const atLimit = !wholeNow && chosen.size >= TV_BULK_EDIT_LIMIT;
  /**
   * A switch needs each channel's current state. Read offscreen rows together
   * and drop missing IDs, keeping the original selection versions for Delete.
   */
  async function chosenForSwitch(): Promise<AdminTvChannel[]> {
    const current = new Map(rows.map((row) => [row.id, row]));
    const ids = [...chosen.keys()].filter((id) => !current.has(id));
    if (ids.length) {
      const page = await listAdminTvChannelPage({ ids, limit: TV_BULK_EDIT_LIMIT }, authority);
      for (const row of page.items) current.set(row.id, row);
      if (page.items.length !== ids.length)
        setChosen(new Map([...chosen].filter(([id]) => current.has(id))));
    }
    return [...chosen.keys()].map((id) => current.get(id)).filter((row) => row !== undefined);
  }

  /** Chooses or lets go of some of this page's rows, up to what one bulk edit carries. */
  function choose(channels: readonly AdminTvChannel[], on: boolean) {
    // Letting go of part of a whole filter leaves the rest of this page chosen one by one.
    const next = new Map(wholeNow ? rows.map((row) => [row.id, row] as const) : chosen);
    for (const channel of channels) {
      if (!on) next.delete(channel.id);
      else if (!next.has(channel.id) && next.size < TV_BULK_EDIT_LIMIT)
        next.set(channel.id, channel);
    }
    setWhole(null);
    setChosen(next);
  }
  // The row last ticked or cleared on its own: Shift takes every row from it.
  const anchor = useRef<string | null>(null);
  /** One row, or with Shift every row between it and the last one, as shown. */
  function chooseRow(channel: AdminTvChannel, on: boolean, extendRange: boolean) {
    const to = rows.indexOf(channel);
    const from = extendRange ? rows.findIndex((row) => row.id === anchor.current) : -1;
    // On another page, or no longer listed: there is no range to take.
    if (from < 0) {
      anchor.current = channel.id;
      choose([channel], on);
      return;
    }
    const range = rows.slice(Math.min(from, to), Math.max(from, to) + 1);
    // From the last row outwards: where the limit cuts the range, it ends in one piece.
    choose(from > to ? range.reverse() : range, on);
  }
  const clearChosen = () => {
    anchor.current = null;
    setWhole(null);
    setChosen(new Map());
  };

  const { placing, moving, numbering, setNumbering, startPlacing, stopPlacing } = useMoveChannels(
    () => {
      const list = showWhole();
      const was = { sort, whole };
      setSort("number");
      return () => {
        list();
        setSort(was.sort);
        setWhole(was.whole);
      };
    },
  );

  /** Takes all that is chosen, in the order it has now, to `next`. */
  const withChosen = (next: (request: NumberingRequest) => void) =>
    action.run(async () => {
      setError("");
      setNotice("");
      if (!wholeNow) {
        const channels = [...chosen.values()].sort(byNumber);
        next({
          ids: channels.map((channel) => channel.id),
          name: channels.length === 1 ? channels[0]!.name : undefined,
        });
        return;
      }
      try {
        const { ids, matching: found } = await listAdminTvChannelIds(filter, authority);
        if (found > ids.length) {
          setError(
            t("web.admin.tv.builder.collection.addAllTooMany", {
              count_text: formatCount(found),
              limit_text: formatCount(ids.length),
            }),
          );
          return;
        }
        if (ids.length === 0) setNotice(t("web.admin.tv.live.switch.nothingLeft"));
        else next({ ids });
      } catch (err) {
        setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });
  const anyLive = wholeNow
    ? origin !== "scheduled"
    : [...chosen.values()].some((channel) => channel.live);
  const requestOf = (channel: AdminTvChannel) => ({ ids: [channel.id], name: channel.name });

  /** Asks about putting dragged channels where they were let go; with none there that has a number, for one. */
  const dropped = (channel: AdminTvChannel, together: boolean, place: Dropped) => {
    const next = (request: NumberingRequest) =>
      place ? setNumbering({ request, place }) : startPlacing(request);
    if (together) void withChosen(next);
    else next(requestOf(channel));
  };

  /** A copy, off and under the next free number; the page goes to it, to name it and turn it on. */
  const duplicate = (channel: AdminTvChannel) =>
    action.run(async () => {
      setError("");
      setNotice("");
      try {
        const copy = await duplicateAdminTvChannel(channel.id, {}, authority);
        void invalidate();
        toast.success(t("web.admin.tv.builder.list.duplicated", { name: copy.channel.value.name }));
        navigate(`/admin/live/channels/${encodeURIComponent(copy.channel.value.id)}`);
      } catch (err) {
        setError(
          isTvLimitReached(err)
            ? t("web.admin.tv.channels.limitReached")
            : readableErrorText(err, t("web.admin.tv.common.actionFailed")),
        );
      }
    });

  function setEnabled(enabled: boolean) {
    const nothing = () =>
      setNotice(
        t(
          enabled
            ? "web.admin.tv.channels.bulk.alreadyOn"
            : "web.admin.tv.channels.bulk.alreadyOff",
        ),
      );
    const done = (changed: number) =>
      t(enabled ? "web.admin.tv.channels.bulk.turnedOn" : "web.admin.tv.channels.bulk.turnedOff", {
        count: changed,
        count_text: formatCount(changed),
      });
    setError("");
    setWarnings([]);
    setNotice("");
    return action.run(async () => {
      let asking = false;
      try {
        let changed: number;
        if (wholeNow) {
          // The whole of a filter: the server finds the channels. No id leaves the page.
          const switched = await switchAdminTvChannels(enabled, filter, matching, authority);
          setWarnings(switched.warnings as AdminTvWarning[]);
          changed = switched.changed;
          if (switched.failed > 0) {
            // Part of it was not done. That is said as it is, a line a
            // reason, never as a success; what is left stays chosen.
            setError(
              [
                ...(changed > 0 ? [done(changed)] : []),
                ...switched.failures.map((failure) => switchFailureText(t, failure, sources.data)),
              ].join("\n"),
            );
            return;
          }
        } else {
          const items = bulkEnabledItems(await chosenForSwitch(), enabled);
          if (items.length > 0) {
            const written = await bulkUpdateAdminTvChannels(items, authority);
            setWarnings([...new Set(written.flatMap((channel) => channel.warnings))]);
          }
          changed = items.length;
        }
        // Nothing would change, or changed: say so instead of doing nothing.
        if (changed === 0) {
          nothing();
          return;
        }
        if (enabled) void warnShared(wholeNow ? filter : { ids: [...chosen.keys()] }, authority);
        clearChosen();
        toast.success(done(changed));
      } catch (err) {
        // The edit of chosen channels is all or nothing: one stale row means
        // nothing changed, and the selection stays for another try, each
        // channel read again first. A whole list the server refuses is not
        // switched at all: it stays chosen with its count as it is now, and
        // turning it off is asked about again.
        const refused = wholeNow
          ? await explainRefusedSwitch(
              t,
              err,
              async () => (await shown.refetch()).data?.counts.matching,
            )
          : undefined;
        if (refused) {
          if (refused.left === 0) {
            setWhole(null);
            setNotice(t("web.admin.tv.live.switch.nothingLeft"));
          } else if (enabled) setError(refused.text);
          else {
            asking = true;
            setAskingOff({ error: refused.text });
          }
          return;
        }
        if (wholeNow) setWhole(null);
        setError(
          isTvEditConflict(err)
            ? t("web.admin.tv.channels.bulk.conflict")
            : readableErrorText(err, t("web.admin.tv.common.actionFailed")),
        );
      } finally {
        if (!asking) setAskingOff(null);
        void invalidate();
      }
    });
  }

  /** Turns off what is chosen, or asks first. */
  const turnOff = () =>
    deciding.run(async () => {
      if (wholeNow) return setAskingOff({});
      const ids = [...chosen.keys()];
      // Every row there is, picked by hand, is the whole list all the same.
      const everything = pageChosen === rows.length && cursors.length === 0 && !nextCursor;
      if (await asksBeforeOff(ids, everything)) setAskingOff({ ids });
      else void setEnabled(false);
    });

  const deleting = useDeleteChannels({
    filter,
    matching,
    whole: wholeNow,
    chosen,
    authority,
    run: action.run,
    onStart: () => {
      setError("");
      setNotice("");
    },
    onError: setError,
    onNotice: setNotice,
    onKeep: (left) => setChosen(new Map(left.map((channel) => [channel.id, channel]))),
    onLetGo: () => setWhole(null),
    onDone: clearChosen,
    recount: async () => (await shown.refetch()).data?.counts.matching,
  });
  // Nothing is chosen any more: there is nothing left to ask about.
  if (deleting.asking && !action.pending && !wholeNow && chosen.size === 0) deleting.close();

  const rowProps = (channel: AdminTvChannel): ComponentProps<typeof ChannelRow> => ({
    channel,
    airing: airingOf(channel.id),
    unavailable:
      settings.data && !settings.data.value.enabled
        ? t("web.admin.tv.settings.turnedOff", { label })
        : settings.data && channel.live && !settings.data.value.live_enabled
          ? t("web.admin.tv.settings.turnedOff", {
              label: t("web.admin.tv.nav.sources"),
            })
          : undefined,
    collections: collections.data,
    selected: isChosen(channel),
    selectable: !working && (isChosen(channel) || !atLimit),
    onSelect: (on, extendRange) => chooseRow(channel, on, extendRange),
    onDuplicate: () => void duplicate(channel),
    onNumber: () => startPlacing(requestOf(channel)),
    onSourceNumber: channel.live?.number_overridden
      ? () =>
          setNumbering({
            request: requestOf(channel),
            place: { source: true },
          })
      : undefined,
    placing: placing
      ? {
          moving: moving.has(channel.id),
          onPlace:
            channel.number && !moving.has(channel.id)
              ? () =>
                  setNumbering({
                    request: placing,
                    place: { side: "after", anchor: channel },
                  })
              : undefined,
        }
      : undefined,
    busy: working,
  });

  const pager =
    cursors.length > 0 || nextCursor ? (
      <ChannelListPager
        page={cursors.length + 1}
        pages={Math.max(cursors.length + 1, Math.ceil(matching / PAGE_SIZE))}
        settled={settled}
        onPrevious={() => setHistory({ scope, cursors: cursors.slice(0, -1) })}
        // A page shown while the next loads has the cursor of its own
        // filters, which the server refuses with others; and a page being
        // read again (after a Retry, a write) may hold a cursor the server
        // no longer takes. Its next page waits for the answer.
        onNext={
          nextCursor && !shown.isPlaceholderData && !shown.isFetching
            ? () => setHistory({ scope, cursors: [...cursors, nextCursor] })
            : undefined
        }
      />
    ) : null;

  return (
    <div className={cn("space-y-4 pb-4 sm:pb-6", CHANNEL_LIST_CONTAINER, TOUCH_TARGETS)}>
      <PageHeader
        title={t("web.admin.tv.channels.title")}
        subtitle={
          counts && numbers.data?.next_number
            ? t("web.admin.tv.builder.list.nextNumber", {
                count: counts.total,
                count_text: formatCount(counts.total),
                on: formatCount(counts.available),
                number: numbers.data.next_number,
              })
            : t("web.admin.tv.channels.subtitle")
        }
        actions={
          <>
            {settings.data?.value.enabled && (
              <Button asChild variant="outline">
                <Link to={`${LIVE_PATH}?view=grid`} title={t("web.admin.tv.setup.guideHelp")}>
                  <CalendarDays aria-hidden="true" />
                  {t("web.admin.tv.setup.guide")}
                </Link>
              </Button>
            )}
            {setup.trigger}
          </>
        }
      />

      <ChannelsOffNotices settings={settings.data?.value} live={rows.some((c) => c.live)} />
      {settings.data?.value.live_enabled ? <LiveFailingNotice /> : null}
      {error ? (
        <p role="alert" className="text-destructive text-sm whitespace-pre-line">
          {error}
        </p>
      ) : null}
      {notice ? (
        <p role="status" className="surface-panel-subtle rounded-xl p-3 text-sm">
          {notice}
        </p>
      ) : null}
      <TvWarnings warnings={warnings} />

      {!shown.data && !shown.isError ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.admin.tv.channels.loading")}
        </p>
      ) : counts && counts.total === 0 && !shown.isError ? (
        <div className="px-1 py-8 text-center">
          <Tv className="text-muted-foreground mx-auto size-8" aria-hidden="true" />
          <h2 className="mt-3 text-lg font-semibold">{t("web.admin.tv.setup.empty")}</h2>
          <p className="text-muted-foreground mx-auto mt-1 max-w-md text-sm">
            {t("web.admin.tv.setup.emptyHelp")}
          </p>
          <div className="mx-auto mt-6 grid max-w-3xl gap-3 text-start @min-[42rem]/channels:grid-cols-2">
            {setup.choices}
          </div>
        </div>
      ) : (
        <>
          {placing ? (
            <PlacingBar
              count={placing.ids.length}
              name={placing.name}
              onNumber={(number) => setNumbering({ request: placing, place: { number } })}
              onCancel={stopPlacing}
            />
          ) : null}
          <ChannelListFilters
            {...controls}
            open
            sort={placing ? undefined : sort}
            // A place is picked in the order of the numbers.
            onSort={
              placing
                ? undefined
                : (next) => {
                    setSort(next);
                    if (next !== "number") setArranging(false);
                  }
            }
          />

          {placing ? null : (
            <ChannelBulkBar
              before={cursors.length * PAGE_SIZE}
              shown={rows.length}
              chosenHere={pageChosen}
              chosen={chosenCount}
              elsewhere={elsewhere}
              matching={matching}
              whole={wholeNow}
              settled={settled}
              working={working}
              atLimit={atLimit}
              onPage={(checked) => (wholeNow ? clearChosen() : choose(rows, checked))}
              onWhole={() => {
                anchor.current = null;
                setChosen(new Map());
                setWhole(filterScope);
              }}
              onTurnOn={() => void setEnabled(true)}
              onTurnOff={() => void turnOff()}
              onCollect={() => setCollecting(true)}
              onNumber={() => void withChosen(startPlacing)}
              onSourceNumbers={
                anyLive
                  ? () =>
                      void withChosen((request) =>
                        setNumbering({ request, place: { source: true } }),
                      )
                  : undefined
              }
              onDelete={canDelete ? deleting.ask : undefined}
              onClear={clearChosen}
            >
              <Button
                type="button"
                size="sm"
                variant={arranging ? "secondary" : "outline"}
                aria-pressed={arranging}
                onClick={() => {
                  if (!arranging) setSort("number");
                  setArranging(!arranging);
                }}
              >
                <ArrowUpDown aria-hidden="true" />
                {t("web.admin.tv.channels.arrange.toggle")}
              </Button>
            </ChannelBulkBar>
          )}

          {arranging && !placing ? (
            <p role="status" className="surface-panel-subtle rounded-xl p-3 text-sm">
              {t("web.admin.tv.channels.arrange.help")}
            </p>
          ) : null}

          {lastSwitch.data && !placing ? (
            <p className="text-muted-foreground text-xs">
              {t(
                lastSwitch.data.enabled
                  ? "web.admin.tv.channels.switch.lastOn"
                  : "web.admin.tv.channels.switch.lastOff",
                {
                  when: formatDateTime(lastSwitch.data.at),
                  changed_text: formatCount(lastSwitch.data.changed),
                  failed_text: formatCount(lastSwitch.data.failed),
                },
              )}
            </p>
          ) : null}

          {shown.isError ? (
            // The search and the filters stay, to be changed: a search too
            // long or a place in the list that no longer exists is not
            // mended by asking for the same again.
            <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
              {t("web.admin.tv.channels.loadFailed")}
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => {
                  if (cursors.length === 0) {
                    void shown.refetch();
                    return;
                  }
                  // A later page failed, perhaps for its cursor: the list is
                  // read again from its first page, on the server. The first
                  // page held from before carries the cursor that failed.
                  setHistory({ scope, cursors: [] });
                  void refreshPages();
                }}
              >
                {t("common.retry")}
              </Button>
            </div>
          ) : rows.length === 0 ? (
            <div className="flex flex-wrap items-center gap-2 text-sm">
              <p className="text-muted-foreground">
                {t(
                  // What the page opens with, and nothing else asked for: no channel is on.
                  Object.keys(filter).length === 1 && filter.available
                    ? "web.admin.tv.channels.noneEnabled"
                    : "web.admin.tv.channels.noMatches",
                )}
              </p>
              {filter.available ? (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => controls.onState("all")}
                >
                  {t("web.admin.tv.channels.showAll")}
                </Button>
              ) : null}
            </div>
          ) : arranging && !placing ? (
            <ArrangeList rows={rows} isChosen={isChosen} chosenCount={chosenCount} onDrop={dropped}>
              {(lifted) => (
                <ChannelTable busy={!settled}>
                  {rows.map((channel) => (
                    <ArrangedChannelRow
                      key={channel.id}
                      {...rowProps(channel)}
                      lifted={lifted(channel)}
                      busy={working || !settled}
                    />
                  ))}
                </ChannelTable>
              )}
            </ArrangeList>
          ) : (
            <ChannelTable busy={!settled}>
              {rows.map((channel) => (
                <ChannelRow key={channel.id} {...rowProps(channel)} />
              ))}
            </ChannelTable>
          )}
          {shown.isError ? null : pager}
          {rows.length > 0 && (
            <p className="text-muted-foreground text-xs">{t("web.admin.tv.setup.checkGuide")}</p>
          )}
        </>
      )}

      {collecting && (
        <AddToCollectionDialog
          channelIds={[...chosen.keys()]}
          onClose={() => setCollecting(false)}
          onAdded={(collection, added) => {
            setCollecting(false);
            clearChosen();
            void invalidate();
            toast.success(
              t("web.admin.tv.live.collect.added", { ...counted(added), name: collection.name }),
            );
          }}
        />
      )}
      {numbering ? (
        <ChannelNumbersDialog
          request={numbering.request}
          place={numbering.place}
          picking={placing !== null}
          onSide={(side) =>
            setNumbering(
              "anchor" in numbering.place
                ? { ...numbering, place: { ...numbering.place, side } }
                : numbering,
            )
          }
          onClose={() => setNumbering(null)}
          onSaved={() => {
            setNumbering(null);
            if (placing) stopPlacing();
            clearChosen();
          }}
        />
      ) : null}
      {setup.dialog}
      {askingOff ? (
        <ChannelsOffConfirm
          count={askingOff.ids?.length ?? matching}
          scope={askingOff.ids?.join(",") ?? filterScope}
          among={async (ids, signal) => {
            const picked = askingOff.ids;
            if (picked) return ids.filter((id) => picked.includes(id));
            const page = await listAdminTvChannelPage(
              { ...filter, ids, limit: ids.length },
              authority,
              signal,
            );
            return page.items.map((channel) => channel.id);
          }}
          pending={action.pending}
          // Its count is the promise: none is made while it is read again.
          disabled={!askingOff.ids && !settled}
          error={askingOff.error}
          onClose={() => setAskingOff(null)}
          onConfirm={() => void setEnabled(false)}
        />
      ) : null}
      <ChannelsDeleteConfirm
        count={chosenCount}
        elsewhere={elsewhere}
        whole={wholeNow}
        settled={settled}
        working={working}
        running={action.running}
        deleting={deleting}
      />
    </div>
  );
}
