import { useEffect, useId, useRef, useState } from "react";
import { ListVideo, Search } from "lucide-react";
import { Link } from "react-router";
import { toast } from "sonner";

import { captureAdminTvAuthority, TV_BULK_EDIT_LIMIT } from "@/api/v2/adminTv";
import {
  getAdminTvJob,
  listAdminTvSourceChannelPage,
  refreshAdminTvGuideSource,
  switchAdminTvSourceChannels,
  type AdminTvGuideSource,
  type AdminTvJob,
  type AdminTvSource,
  type AdminTvSourceChannel,
  type AdminTvSourceChannelQuery,
  type AdminTvSourceChannelSwitch,
} from "@/api/v2/adminTvLive";
import {
  readableErrorText,
  V2ProblemError,
  v2RetryDelayMs,
  V2TransportError,
} from "@/api/v2/request";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminTvGroupPage, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useDebounce } from "@/hooks/useDebounce";
import { useT, type MessageKey } from "@/i18n";
import { mapLimit } from "@/lib/mapLimit";
import { cn } from "@/lib/utils";

import { AddToCollectionDialog } from "../AddToCollectionDialog";
import { ChannelBulkBar } from "../ChannelBulkBar";
import { ChannelListPager } from "../ChannelListPager";
import { CHANNEL_LIST_CONTAINER } from "../channelListLayout";
import { focusHeading } from "../tvText";
import { useSingleFlight } from "../useGuardedEditor";
import { useWarnSharedNumbers } from "../useWarnSharedNumbers";
import { ChannelEditDialog } from "./ChannelEditDialog";
import { GroupCollectionDialog } from "./GroupCollectionDialog";
import { useStartOnce } from "./justAdded";
import { ChannelsOffConfirm } from "./LiveNotices";
import {
  daysUntilRemoved,
  followJob,
  jobRunning,
  JobStillRunning,
  SOURCE_CHANNEL_STATES,
  sourceChannelQuery,
  switchEdits,
  type SourceChannelState,
} from "./liveLogic";
import {
  adminTvLiveKeys,
  useAdminTvSourceChannelPage,
  useAdminTvSourceGroupCounts,
  useAdminTvSourceGroups,
  useRereadAfterRefresh,
  useWriteSourceChannel,
} from "./liveQueries";
import { counted, guideSourceHref, heldText } from "./liveText";
import { SourceChannelRow, SourceChannelTable } from "./SourceChannelTable";
import { SourceGroupPicker } from "./SourceGroupPicker";
import { guideAdvice, unseenByGuide } from "./sourceHealth";
import { explainRefusedSwitch, useAsksBeforeOff } from "./turnOff";

const PAGE_SIZE = 50;
const ALL_GROUPS = "\u0000all";
/** How long typing pauses before the server is asked. */
const SEARCH_WAIT_MS = 300;
/** How many guide refreshes are asked for, and then followed, at once: the server runs one at a time. */
const GUIDES_AT_ONCE = 4;
/** The least time one request for a refresh takes: 400 guides stay under the server's rate limit. */
const GUIDE_START_MS = 50;
/** How often a refresh the rate limit refused is asked for again. */
const GUIDE_START_RETRIES = 5;

/**
 * Asks for a guide's refresh; null when it could not be started. Another tab,
 * or this page opened again while it still asks, shares the server's rate
 * limit: a refused request waits as long as the server says.
 */
async function startGuideRefresh(
  id: string,
  authority: ReturnType<typeof captureAdminTvAuthority>,
): Promise<AdminTvJob | null> {
  for (let retries = 0; ; retries++) {
    try {
      return await refreshAdminTvGuideSource(id, authority);
    } catch (error) {
      const refused =
        (error instanceof V2ProblemError || error instanceof V2TransportError) &&
        error.status === 429;
      if (!refused || retries === GUIDE_START_RETRIES) return null;
      await new Promise((resolve) => setTimeout(resolve, v2RetryDelayMs(error, 1000)));
    }
  }
}

const STATE_TEXT: Record<SourceChannelState, MessageKey> = {
  all: "web.admin.tv.live.channels.state.all",
  on: "web.admin.tv.live.channels.state.on",
  off: "web.admin.tv.live.channels.state.off",
  withGuide: "web.admin.tv.live.channels.state.withGuide",
  noGuide: "web.admin.tv.live.channels.state.noGuide",
  byName: "web.admin.tv.live.channels.state.byName",
  sharedGuide: "web.admin.tv.live.channels.state.sharedGuide",
  gone: "web.admin.tv.live.channels.state.gone",
  unplayable: "web.admin.tv.live.channels.state.unplayable",
};

/**
 * The channels a source lists: found by search, a state and the source's own
 * groups, a page at a time, and turned on, turned off or added to a TV
 * collection many at once. A source can list tens of thousands, so the
 * server filters, searches and pages, and only the page shown is read; the
 * counts come with the source and its groups. What is chosen stays chosen
 * across pages and searches until it is acted on or cleared; "Select all"
 * of whatever is listed is turned on or off as that, in one write.
 */
export function SourceChannelsPanel({
  source,
  guideSources,
  channelsAdded = false,
  matchNow = false,
  headingId,
}: {
  source: AdminTvSource;
  guideSources: readonly AdminTvGuideSource[];
  /** Whether a refresh from this page has just added channels. */
  channelsAdded?: boolean;
  /** Read the guides once, without being asked: the source was just added. */
  matchNow?: boolean;
  headingId: string;
}) {
  const t = useT();
  const sourceId = source.id;
  /**
   * A channel the source no longer lists, and when it is removed: never
   * while the source is off, whose time off does not count.
   */
  const goneText = (channel: AdminTvSourceChannel) => {
    const left = daysUntilRemoved(channel.removal_in_seconds);
    if (left === null) return t("web.admin.tv.live.channels.gone");
    if (!source.enabled) return t("web.admin.tv.live.channels.keptWhileOff");
    return left === 0
      ? t("web.admin.tv.live.channels.removedNext")
      : t("web.admin.tv.live.channels.removedIn", counted(left));
  };
  const browse = useAdminTvGroupPage<string>();
  const groupsRead = useAdminTvSourceGroups(sourceId, browse, !browse.searching);
  const invalidateTv = useInvalidateAdminTv();
  const [typed, setTyped] = useState("");
  const search = useDebounce(typed.trim(), SEARCH_WAIT_MS);
  const [state, setState] = useState<SourceChannelState>("all");
  const [group, setGroup] = useState(ALL_GROUPS);
  const [chosen, setChosen] = useState<ReadonlySet<string>>(new Set());
  // The filters every channel of was chosen as that; what they keep is the server's to say.
  const [selectedScope, setSelectedScope] = useState<string | null>(null);
  const [editing, setEditing] = useState<AdminTvSourceChannel | null>(null);
  const [collecting, setCollecting] = useState(false);
  // What turning off is asked about: channels by id (`clear` when they were
  // picked, not switched in their row), or all that is listed.
  const [askingOff, setAskingOff] = useState<{
    picked?: { ids: string[]; clear: boolean };
    error?: string;
  } | null>(null);
  // The group a collection is being made of, from the dialog that makes it.
  const [making, setMaking] = useState<string | null>(null);
  const action = useSingleFlight();
  const deciding = useSingleFlight();
  const asksBeforeOff = useAsksBeforeOff();
  const working = action.pending || deciding.pending;
  const editOpener = useRef<HTMLElement | null>(null);
  const searchId = useId();

  const groups = (groupsRead.data?.items ?? []).filter((row) => row.name !== "");
  const moreGroups = groupsRead.data?.nextCursor;
  const pagedGroups = browse.typed !== "" || browse.searching || browse.page > 1 || !!moreGroups;
  // A selected group can be on another page or outside the search. Only a
  // complete listing or a lookup of that name can tell us it disappeared.
  const inPage = groups.find((row) => row.name === group);
  const completeGroups = groupsRead.isSuccess && !pagedGroups;
  const selectedGroup = useAdminTvSourceGroupCounts(
    sourceId,
    group !== ALL_GROUPS && !inPage && !completeGroups ? [group] : [],
  );
  if (group !== ALL_GROUPS && !inPage && (completeGroups || selectedGroup.data?.length === 0))
    setGroup(ALL_GROUPS);
  const groupName = group === ALL_GROUPS ? null : group;
  const filter = sourceChannelQuery(state, search, groupName);
  // A cursor belongs to the filters that made it.
  const scope = JSON.stringify([sourceId, filter]);
  const [history, setHistory] = useState<{ scope: string; cursors: string[] }>({
    scope,
    cursors: [],
  });
  const cursors = history.scope === scope ? history.cursors : [];
  const query: AdminTvSourceChannelQuery = { ...filter, limit: PAGE_SIZE, cursor: cursors.at(-1) };
  const channels = useAdminTvSourceChannelPage(sourceId, query);
  // The first page carries how many the filters keep; it is the same read while that page is shown.
  const first = useAdminTvSourceChannelPage(sourceId, { ...query, cursor: undefined });
  useRereadAfterRefresh(
    source.last_refresh_at,
    adminTvLiveKeys.sourceChannels(sourceId),
    adminTvLiveKeys.sourceGroups(sourceId),
  );
  const pendingFilter = typed.trim() !== search || channels.isPlaceholderData;
  const rows = channels.data?.items ?? [];
  // A later page that has emptied (its channels were switched away or
  // removed) is not a place to be left: back to the first.
  if (channels.isSuccess && !channels.isFetching && rows.length === 0 && cursors.length > 0)
    setHistory({ scope, cursors: [] });
  const nextCursor = channels.data?.nextCursor;

  const total =
    typed.trim() === search && !first.isPlaceholderData ? first.data?.matching : undefined;
  // It goes with the filters it was chosen under. Its count is the list's own, as it is now.
  const whole = selectedScope === scope && !channels.isError && total !== 0;
  if (selectedScope !== null && !whole) setSelectedScope(null);
  if (askingOff && !askingOff.picked && !whole) setAskingOff(null);
  const isChosen = (channel: AdminTvSourceChannel) => whole || chosen.has(channel.channel_id);
  const chosenCount = whole ? (total ?? 0) : chosen.size;
  const pageChosen = rows.filter(isChosen).length;
  // Picked channels on another page or outside these filters: bulk actions still take them.
  const elsewhere = whole ? 0 : chosen.size - pageChosen;
  /** Back to the row's Edit button; to the heading when the row is no longer listed. */
  const restoreEditFocus = () =>
    requestAnimationFrame(() => {
      if (editOpener.current?.isConnected) editOpener.current.focus();
      else focusHeading(headingId);
    });
  /** Chooses or lets go of some of this page's rows. */
  function choose(channels: readonly AdminTvSourceChannel[], on: boolean) {
    // Letting go of part of a whole choice leaves the rest of this page chosen one by one.
    const next = new Set(whole ? rows.map((row) => row.channel_id) : chosen);
    for (const channel of channels) {
      if (on) next.add(channel.channel_id);
      else next.delete(channel.channel_id);
    }
    setSelectedScope(null);
    setChosen(next);
  }
  // The row last ticked or cleared on its own: Shift takes every row from it.
  const anchor = useRef<string | null>(null);
  /** One row, or with Shift every row between it and the last one, as shown. */
  function chooseRow(channel: AdminTvSourceChannel, on: boolean, extendRange: boolean) {
    const to = rows.indexOf(channel);
    const from = extendRange ? rows.findIndex((row) => row.channel_id === anchor.current) : -1;
    // On another page, or no longer listed: there is no range to take.
    if (from < 0) {
      anchor.current = channel.channel_id;
      choose([channel], on);
      return;
    }
    choose(rows.slice(Math.min(from, to), Math.max(from, to) + 1), on);
  }
  const clearChoice = () => {
    anchor.current = null;
    setChosen(new Set());
    setSelectedScope(null);
  };
  const reread = () => {
    void invalidateTv();
  };

  const withoutGuide = source.unmapped_count;
  const refreshable = guideSources.filter((guide) => guide.enabled && guide.config_present);
  const guideRefresh = useSingleFlight();
  // Channels turned on, matched or added here wait for a guide read; once it
  // was read from here, none does.
  const [guideDue, setGuideDue] = useState<boolean>();
  const advice = guideAdvice(
    refreshable,
    guideDue ?? (channelsAdded || unseenByGuide(source, refreshable)),
  );
  const leaving = useRef<AbortController | null>(null);
  useEffect(() => () => leaving.current?.abort(), []);
  /**
   * Asks the server to refresh every guide source that is on, then follows the
   * jobs and reads the channels again. Leaving the page stops only the
   * following: a guide not asked for would stay as it is for hours.
   */
  const refreshGuide = () =>
    guideRefresh.run(async () => {
      const controller = new AbortController();
      leaving.current = controller;
      const authority = captureAdminTvAuthority();
      const started = await mapLimit(refreshable, GUIDES_AT_ONCE, async (guide) => {
        const [job] = await Promise.all([
          startGuideRefresh(guide.id, authority),
          new Promise((resolve) => setTimeout(resolve, GUIDE_START_MS)),
        ]);
        return job;
      });
      let gaveUp = false;
      const jobs = await mapLimit(started, GUIDES_AT_ONCE, async (job) => {
        // The guides are read in turn: past one still running, the others wait too.
        if (!job || gaveUp || controller.signal.aborted) return job;
        try {
          return await followJob(job, (id, signal) => getAdminTvJob(id, authority, signal), {
            signal: controller.signal,
          });
        } catch (error) {
          if (!(error instanceof JobStillRunning)) return null;
          gaveUp = true;
          return error.job;
        }
      });
      if (controller.signal.aborted) return;
      const stillRunning = jobs.some((job) => job && jobRunning(job));
      // A held refresh succeeds as a job and publishes nothing: the guide is as it was.
      const held = jobs.flatMap((job) => job?.held ?? []);
      if (jobs.some((job) => !job || (job.state !== "succeeded" && !jobRunning(job))))
        toast.error(t("web.admin.tv.live.channels.guideRefreshFailed"));
      else if (stillRunning) toast.info(t("web.admin.tv.live.channels.guideRefreshRunning"));
      else if (held.length === 0) {
        setGuideDue(false);
        toast.success(t("web.admin.tv.live.channels.guideRefreshed"));
      }
      for (const read of held) toast.warning(heldText(t, read, true));
      reread();
    });

  useStartOnce(matchNow && refreshable.length > 0 && withoutGuide > 0, () => void refreshGuide());

  /**
   * Turns channels on or off through the source's switch: some by id, or
   * ("all") every one the filters keep, as that, in as few writes as it takes.
   */
  const warnShared = useWarnSharedNumbers();
  const setEnabled = (target: readonly string[] | "all", enabled: boolean, clear: boolean) =>
    action.run(async () => {
      const edits: AdminTvSourceChannelSwitch[] =
        target !== "all"
          ? switchEdits(target, enabled)
          : [
              {
                enabled,
                ...(Object.keys(filter).length === 0 ? { all: true } : { filter }),
                expected_matched: total,
              },
            ];
      let asking = false;
      const authority = captureAdminTvAuthority();
      let changed = 0;
      try {
        for (const edit of edits)
          changed += (await switchAdminTvSourceChannels(sourceId, edit, authority)).changed;
        if (clear) {
          if (target === "all") {
            // Only what was sent: a whole choice made while it ran stays.
            setSelectedScope((now) => (now === scope ? null : now));
          } else {
            // Only what was sent: a channel ticked while the edit ran stays ticked.
            const sent = new Set(target);
            setChosen((now) => new Set([...now].filter((id) => !sent.has(id))));
          }
        }
        if (enabled && changed > 0) {
          setGuideDue(true);
          // So many by id are asked about as their source.
          const ids = target === "all" || target.length > TV_BULK_EDIT_LIMIT ? {} : { ids: target };
          void warnShared({ source_id: sourceId, ...ids }, authority);
        }
        if (clear || changed === 0)
          toast.success(
            t(
              enabled
                ? "web.admin.tv.live.channels.turnedOn"
                : "web.admin.tv.live.channels.turnedOff",
              counted(changed),
            ),
          );
      } catch (err) {
        // A whole choice the server refuses is not switched at all: it stays
        // chosen with its count as it is now, and turning it off is asked
        // about again.
        const refused =
          target === "all"
            ? await explainRefusedSwitch(t, err, async () => (await first.refetch()).data?.matching)
            : undefined;
        if (!refused) {
          if (target === "all") setSelectedScope(null);
          toast.error(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
        } else if (refused.left === 0) {
          setSelectedScope(null);
          toast.success(t("web.admin.tv.live.switch.nothingLeft"));
        } else if (enabled) toast.error(refused.text);
        else {
          asking = true;
          setAskingOff({ error: refused.text });
        }
      }
      if (!asking) setAskingOff(null);
      reread();
    });
  const setChosenEnabled = (enabled: boolean) =>
    void setEnabled(whole ? "all" : [...chosen], enabled, true);
  /** Turns channels off by id, or asks first. */
  const turnOff = (ids: string[], everything: boolean, clear: boolean) =>
    deciding.run(async () => {
      if (await asksBeforeOff(ids, everything)) setAskingOff({ picked: { ids, clear } });
      else void setEnabled(ids, false, clear);
    });
  const turnChosenOff = () => {
    if (whole && total !== 1) return setAskingOff({});
    if (whole) {
      // One channel, whatever listed it: it is turned off as that channel.
      const ids = rows.map((channel) => channel.channel_id);
      setSelectedScope(null);
      setChosen(new Set(ids));
      return void turnOff(ids, false, true);
    }
    // Every row there is, picked by hand, is the whole list all the same.
    const everything = pageChosen === rows.length && cursors.length === 0 && !nextCursor;
    void turnOff([...chosen], everything, true);
  };
  /** After a match was chosen by hand: its programs come with the next guide read. */
  const writeChannel = useWriteSourceChannel(sourceId);
  const mapped = (written?: AdminTvSourceChannel) => {
    if (written) writeChannel(written);
    setGuideDue(true);
    reread();
  };

  const pager =
    cursors.length > 0 || nextCursor ? (
      <ChannelListPager
        page={cursors.length + 1}
        pages={
          total === undefined
            ? undefined
            : Math.max(cursors.length + 1, Math.ceil(total / PAGE_SIZE))
        }
        settled={!pendingFilter}
        onPrevious={() => setHistory({ scope, cursors: cursors.slice(0, -1) })}
        onNext={
          nextCursor && !pendingFilter
            ? () => setHistory({ scope, cursors: [...cursors, nextCursor] })
            : undefined
        }
      />
    ) : null;

  return (
    <section aria-labelledby={headingId} className={cn("space-y-3", CHANNEL_LIST_CONTAINER)}>
      <div className="space-y-1">
        <h2 id={headingId} tabIndex={-1} className="text-lg font-semibold outline-none">
          {t("web.admin.tv.live.channels.title")}
        </h2>
        <p className="text-muted-foreground text-sm">
          {t("web.admin.tv.live.channels.summary", {
            ...counted(source.channel_count),
            on: counted(source.enabled_count).count_text,
            guide: counted(source.mapped_count).count_text,
          })}
        </p>
      </div>
      <div className="space-y-3">
        {source.channel_count === 0 ? (
          <p className="text-muted-foreground text-sm">{t("web.admin.tv.live.channels.none")}</p>
        ) : (
          <>
            {withoutGuide > 0 && refreshable.length > 0 ? (
              <div
                role="status"
                className="surface-panel-subtle flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-xl p-3 text-sm"
              >
                <p className="min-w-0 flex-1 basis-64">
                  {typeof advice === "object"
                    ? t("web.admin.tv.live.channels.guideTrouble", {
                        ...counted(withoutGuide),
                        guide: advice.trouble.name,
                      })
                    : t(
                        advice === "behind"
                          ? "web.admin.tv.live.channels.guideBehind"
                          : "web.admin.tv.live.channels.guideRead",
                        counted(withoutGuide),
                      )}
                </p>
                {typeof advice === "object" ? (
                  <Button asChild variant="outline" size="sm">
                    <Link to={guideSourceHref(advice.trouble.id)}>
                      {t("web.admin.tv.live.steps.choose.open", { name: advice.trouble.name })}
                    </Link>
                  </Button>
                ) : null}
                {advice === "behind" ? (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={guideRefresh.pending}
                    onClick={() => void refreshGuide()}
                  >
                    {guideRefresh.pending
                      ? t("web.admin.tv.live.channels.refreshingGuide")
                      : t("web.admin.tv.live.channels.refreshGuide")}
                  </Button>
                ) : null}
                {state !== "noGuide" ? (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => setState("noGuide")}
                  >
                    {t("web.admin.tv.live.channels.showNoGuide")}
                  </Button>
                ) : null}
              </div>
            ) : null}
            <div className="flex flex-wrap items-center gap-2">
              <div className="relative min-w-48 flex-1">
                <Label className="sr-only" htmlFor={searchId}>
                  {t("web.admin.tv.live.channels.search")}
                </Label>
                <Search
                  className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
                  aria-hidden="true"
                />
                <Input
                  id={searchId}
                  className="ps-9"
                  type="search"
                  autoComplete="off"
                  value={typed}
                  maxLength={200}
                  placeholder={t("web.admin.tv.live.channels.searchPlaceholder")}
                  onChange={(event) => {
                    setTyped(event.target.value);
                    setSelectedScope(null);
                  }}
                />
              </div>
              <Select
                value={state}
                onValueChange={(next) => {
                  setState(next as SourceChannelState);
                  setSelectedScope(null);
                }}
              >
                <SelectTrigger
                  aria-label={t("web.admin.tv.live.channels.show")}
                  className="w-36 sm:w-44"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {SOURCE_CHANNEL_STATES.map((option) => (
                    <SelectItem key={option} value={option}>
                      {t(STATE_TEXT[option])}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {groups.length > 0 || pagedGroups || groupName !== null ? (
                <SourceGroupPicker
                  value={groupName}
                  onChange={(next) => {
                    setGroup(next ?? ALL_GROUPS);
                    setSelectedScope(null);
                  }}
                  groups={groups.map((row) => row.name)}
                  browse={browse}
                  nextCursor={moreGroups}
                  loading={browse.searching || groupsRead.isPending}
                  searchable={pagedGroups}
                />
              ) : null}
              {groupName !== null ? (
                <Button type="button" variant="outline" onClick={() => setMaking(groupName)}>
                  <ListVideo className="size-4" aria-hidden="true" />
                  {t("web.admin.tv.live.groupCollection.open")}
                </Button>
              ) : null}
            </div>
            {groupsRead.isError || selectedGroup.isError ? (
              <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
                {t("web.admin.tv.live.field.followedGroupsLoadFailed")}
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => void (groupsRead.isError ? groupsRead : selectedGroup).refetch()}
                >
                  {t("common.retry")}
                </Button>
              </div>
            ) : null}

            <ChannelBulkBar
              label={t("web.admin.tv.live.channels.bulkLabel")}
              before={cursors.length * PAGE_SIZE}
              shown={rows.length}
              chosenHere={pageChosen}
              chosen={chosenCount}
              elsewhere={elsewhere}
              matching={total ?? 0}
              whole={whole}
              settled={!pendingFilter && (total !== undefined || channels.isError)}
              working={working}
              // What is chosen while a switch runs stays chosen after it.
              choiceLocked={false}
              atLimit={false}
              onPage={(checked) => (whole ? clearChoice() : choose(rows, checked))}
              onWhole={() => {
                anchor.current = null;
                setChosen(new Set());
                setSelectedScope(scope);
              }}
              onTurnOn={() => setChosenEnabled(true)}
              onTurnOff={turnChosenOff}
              onCollect={() => setCollecting(true)}
              onClear={clearChoice}
            >
              {whole ? (
                // What a whole choice turns on or off, by what narrows the list.
                <>
                  <Badge variant="outline" dir="auto">
                    {groupName ?? t("web.admin.tv.live.channels.allGroups")}
                  </Badge>
                  {state !== "all" ? <Badge variant="outline">{t(STATE_TEXT[state])}</Badge> : null}
                  {search ? (
                    <Badge variant="outline" dir="auto" className="max-w-48 truncate">
                      {search}
                    </Badge>
                  ) : null}
                </>
              ) : null}
            </ChannelBulkBar>

            {channels.isError ? (
              <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
                {t("web.admin.tv.live.channels.loadFailed")}
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => void channels.refetch()}
                >
                  {t("common.retry")}
                </Button>
              </div>
            ) : !channels.data ? (
              <p role="status" className="text-muted-foreground text-sm">
                {t("common.loading")}
              </p>
            ) : rows.length === 0 ? (
              <p role="status" className="text-muted-foreground py-4 text-center text-sm">
                {t("web.admin.tv.live.channels.noMatch")}
              </p>
            ) : (
              <SourceChannelTable labelledBy={headingId} busy={pendingFilter}>
                {rows.map((channel) => (
                  <SourceChannelRow
                    key={channel.channel_id}
                    channel={channel}
                    goneText={channel.present ? undefined : goneText(channel)}
                    guideSources={guideSources}
                    selected={isChosen(channel)}
                    busy={pendingFilter}
                    switching={working}
                    onSelect={(on, extendRange) => chooseRow(channel, on, extendRange)}
                    onMapped={mapped}
                    onSwitch={(on) =>
                      on
                        ? void setEnabled([channel.channel_id], true, false)
                        : void turnOff([channel.channel_id], false, false)
                    }
                    onEdit={(opener) => {
                      editOpener.current = opener;
                      setEditing(channel);
                    }}
                  />
                ))}
              </SourceChannelTable>
            )}
            {pager}
          </>
        )}
      </div>

      {editing ? (
        <ChannelEditDialog
          channel={editing}
          guideSources={guideSources}
          numberMode={source.number_mode}
          onClose={() => {
            setEditing(null);
            restoreEditFocus();
          }}
          onSaved={() => {
            setEditing(null);
            toast.success(t("web.admin.tv.live.channel.saved"));
            restoreEditFocus();
            mapped();
          }}
          reread={async () => {
            // A concurrent edit can move the channel off this page or out of its filters.
            const fresh = await listAdminTvSourceChannelPage(sourceId, {
              channel_id: editing.channel_id,
              limit: 1,
            });
            return fresh.items.find((item) => item.channel_id === editing.channel_id) ?? null;
          }}
        />
      ) : null}
      {askingOff ? (
        <ChannelsOffConfirm
          count={askingOff.picked?.ids.length ?? total ?? 0}
          scope={askingOff.picked?.ids.join(",") ?? scope}
          among={async (ids, signal) => {
            const picked = askingOff.picked?.ids;
            if (picked) return ids.filter((id) => picked.includes(id));
            // A source plays few channels at once, its stream limit: each is
            // looked up among the ones selected.
            const pages = await Promise.all(
              ids.map((channel_id) =>
                listAdminTvSourceChannelPage(
                  sourceId,
                  { ...filter, channel_id, limit: 1 },
                  undefined,
                  signal,
                ),
              ),
            );
            return pages.flatMap((page) => page.items.map((channel) => channel.channel_id));
          }}
          pending={action.pending}
          // Its count is the promise: none is made while it is read again.
          disabled={!askingOff.picked && (first.isFetching || total === undefined)}
          error={askingOff.error}
          onClose={() => setAskingOff(null)}
          onConfirm={() =>
            void setEnabled(askingOff.picked?.ids ?? "all", false, askingOff.picked?.clear ?? true)
          }
        />
      ) : null}
      {making !== null ? (
        <GroupCollectionDialog
          sourceId={sourceId}
          group={making}
          onClose={() => setMaking(null)}
          onMade={(collection) => {
            setMaking(null);
            void invalidateTv();
            toast.success(t("web.admin.tv.live.groupCollection.made", { name: collection.name }));
          }}
        />
      ) : null}
      {collecting ? (
        <AddToCollectionDialog
          channelIds={[...chosen]}
          onClose={() => setCollecting(false)}
          onAdded={(collection, added) => {
            setCollecting(false);
            clearChoice();
            toast.success(
              t("web.admin.tv.live.collect.added", { ...counted(added), name: collection.name }),
            );
            reread();
          }}
        />
      ) : null}
    </section>
  );
}
