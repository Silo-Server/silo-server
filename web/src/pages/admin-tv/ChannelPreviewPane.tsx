import { useId, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { ChevronLeft, ChevronRight, TriangleAlert } from "lucide-react";

import {
  isTvPreviewBusy,
  previewAdminTvScheduleRule,
  type AdminTvSchedulePreview,
  type AdminTvScheduleRule,
} from "@/api/v2/adminTv";
import type { PersonalPreview } from "@/api/v2/personalChannelEditor";
import { readableErrorText, v2RetryDelayMs } from "@/api/v2/request";
import type { TVChannelColor } from "@/api/v2/tv";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { ChannelNumber } from "@/components/tv/ChannelNumber";
import { SEPARATOR } from "@/components/tv/channelName";
import { describeGuideCell, type GuideCellContent } from "@/components/tv/guideCell";
import { GuideCellBody } from "@/components/tv/GuideCellBody";
import { guideCellClass } from "@/components/tv/guideCellClass";
import { slotLength } from "@/components/tv/programText";
import { Button } from "@/components/ui/button";
import { adminTvKeys } from "@/hooks/queries/admin/tv";
import { useDebounce } from "@/hooks/useDebounce";
import { useTVTimeZone } from "@/hooks/useTVTimeZone";
import { useT, type Translate } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { formatLocale, joinList } from "@/lib/appLocale";
import { formatCount, formatDecimal } from "@/lib/numberFormat";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { programKind } from "@/lib/tv/programKind";
import { formatGuideDay, midnightsWithin, nextHourStart } from "@/lib/tv/timeZone";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { cn } from "@/lib/utils";

import {
  ruleCountBody,
  rulePreviewBody,
  selectsNothing,
  type RuleDraft,
  type RulePreviewBody,
} from "./channelRule";
import { previewLane, spanParts, type PreviewLane } from "./channelPreview";
import type { ChannelProgramKind } from "./tvDrafts";

/** How often a busy preview is asked for again before the pane stops and offers a button. */
const PREVIEW_RETRIES = 3;
/** The wait before asking again when the busy server did not say how long. */
const PREVIEW_RETRY_MS = 2_000;
/** The most files a channel schedules from. */
const FILE_LIMIT = 50_000;
/** The lane's scale: an hour is this wide. */
const HOUR_PX = 200;
const HOUR_MS = 3_600_000;
const LANE_HEIGHT = 60;
/** The width the Now marker takes at the start of the ruler. */
const NOW_PX = 100;

/** What the preview's row says of the channel, saved or not. */
export interface PreviewChannel {
  name: string;
  number?: string;
  color?: TVChannelColor;
  logo_url?: string;
  /** The one type set for its programs; "none" for no type, "" for each program's own. */
  kind: ChannelProgramKind;
}

/** "18%", in the language's own digits and form. */
const percent = (share: number): string =>
  share.toLocaleString(formatLocale(), { style: "percent", maximumFractionDigits: 0 });

/** "23h 24m", or "1806.4 days" past two days. */
function spanText(t: Translate, seconds: number): string {
  const span = spanParts(seconds);
  return span.unit === "minutes"
    ? formatRuntimeMinutes(span.minutes)
    : t("web.admin.tv.builder.preview.days", { days: formatDecimal(span.days, 1, 0) });
}

/**
 * The next 24 hours as one guide row: a ruler of hours with a marker at now,
 * and a cell per program, drawn as the viewer's guide draws it. One cell is
 * selected at a time; the arrow keys move along the row, and the selected
 * cell's details are under it.
 */
function GuideLane({
  lane,
  channel,
  airtime,
  sample = false,
}: {
  /** Samples begin at the first listing, which may already be in progress. */
  sample?: boolean;
  lane: PreviewLane;
  channel: PreviewChannel;
  /** Who takes the most airtime, said while no program is picked. */
  airtime: string;
}) {
  const t = useT();
  const { timeZone } = useTVTimeZone();
  const [selectedKey, setSelectedKey] = useState<string | null>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const pxPerMs = HOUR_PX / HOUR_MS;
  const width = Math.max(1, (lane.toMs - lane.fromMs) * pxPerMs);
  const picked = lane.cells.find((cell) => cell.key === selectedKey);
  // The arrow keys start at what is on; it is marked once it is picked.
  const selected = picked ?? lane.cells[0];
  // The hours of the viewer's own clock, as the Full Guide's ruler marks
  // them: a zone half an hour off UTC has its hours on UTC's half hours.
  const hours = useMemo(() => {
    const out: number[] = [];
    for (
      let ms = nextHourStart(lane.fromMs, timeZone);
      ms < lane.toMs;
      ms = nextHourStart(ms, timeZone)
    )
      out.push(ms);
    return out;
  }, [lane.fromMs, lane.toMs, timeZone]);
  const midnights = useMemo(
    () => new Set(midnightsWithin(lane.fromMs, lane.toMs, timeZone)),
    [lane.fromMs, lane.toMs, timeZone],
  );
  const contents = useMemo(() => {
    const map = new Map<string, GuideCellContent>();
    lane.cells.forEach((cell, index) =>
      map.set(
        cell.key,
        describeGuideCell(cell, {
          t,
          summaries: lane.summaries,
          // The row starts at now: its first cell is what is on.
          onNow: index === 0,
          timeZone,
        }),
      ),
    );
    return map;
  }, [lane, t, timeZone]);

  function pick(target: PreviewLane["cells"][number] | undefined, focus: boolean) {
    if (!target) return;
    setSelectedKey(target.key);
    const element = scroller.current?.querySelector<HTMLElement>(
      `[data-cell="${CSS.escape(target.key)}"]`,
    );
    if (focus) element?.focus();
    element?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }
  const at = selected ? lane.cells.indexOf(selected) : -1;
  function move(event: KeyboardEvent<HTMLDivElement>) {
    const next = { ArrowRight: at + 1, ArrowLeft: at - 1, Home: 0, End: lane.cells.length - 1 }[
      event.key
    ];
    if (next === undefined || !lane.cells[next]) return;
    event.preventDefault();
    pick(lane.cells[next], true);
  }

  const slot = picked ? lane.slotOf.get(picked.key) : undefined;
  const content = picked ? contents.get(picked.key) : undefined;
  return (
    <div className="min-w-0 space-y-2">
      <div
        data-guide-color="type"
        data-channel-color={knownChannelColor(channel.color)}
        className="bg-card border-border flex overflow-hidden rounded-xl border"
      >
        {/* The channel as the guide's first column has it. */}
        <div className="border-border w-24 shrink-0 border-e sm:w-56">
          <div className="border-border h-7 border-b" />
          <div className="flex items-center gap-2 px-2 sm:px-3" style={{ height: LANE_HEIGHT }}>
            <ChannelNumber number={channel.number} className="min-w-0" />
            <ChannelBadge channel={channel} size="md" className="max-sm:w-10" />
            <span
              dir="auto"
              className="line-clamp-2 min-w-0 flex-1 text-sm leading-tight font-semibold break-words max-sm:hidden"
            >
              {channel.name}
            </span>
          </div>
        </div>
        <div
          ref={scroller}
          data-testid="preview-lane"
          dir="ltr"
          className="sidebar-scroll min-w-0 flex-1 overflow-x-auto"
        >
          <div className="relative" style={{ width }}>
            <div aria-hidden="true" className="border-border relative h-7 border-b">
              {hours.map((ms) => (
                <span
                  key={ms}
                  className="text-muted-foreground border-border absolute top-0 flex h-full items-center border-s ps-2 text-xs font-medium tabular-nums"
                  style={{ left: (ms - lane.fromMs) * pxPerMs }}
                >
                  {/* Midnight is said as the day it starts, as on the guide. */}
                  <span
                    data-testid="preview-hour"
                    className={cn(
                      midnights.has(ms) && "text-foreground",
                      // The Now marker would cover it, as on the guide's ruler.
                      (ms - lane.fromMs) * pxPerMs < NOW_PX && "invisible",
                    )}
                  >
                    {midnights.has(ms)
                      ? formatGuideDay(ms, timeZone, "short")
                      : formatTime(ms, { timeZone })}
                  </span>
                </span>
              ))}
              <span className="bg-destructive-fill text-destructive-foreground absolute start-1 top-1/2 z-10 -translate-y-1/2 rounded-full px-2 py-0.5 text-[0.6875rem] font-semibold whitespace-nowrap tabular-nums">
                {sample
                  ? formatTime(lane.fromMs, { timeZone })
                  : t("web.tv.guide.nowLine", { time: formatTime(lane.fromMs, { timeZone }) })}
              </span>
            </div>
            <div
              role="listbox"
              aria-orientation="horizontal"
              aria-label={
                sample
                  ? t("web.admin.tv.builder.preview.laneHint")
                  : t("web.admin.tv.builder.preview.laneLabel")
              }
              className="relative"
              style={{ height: LANE_HEIGHT }}
              onKeyDown={move}
            >
              {lane.cells.map((cell) => {
                // A slot can begin before now. Clip its box to the preview,
                // keeping the original program times in the label and details.
                const start = Math.max(cell.startMs, lane.fromMs);
                const end = Math.min(cell.endMs, lane.toMs);
                const left = (start - lane.fromMs) * pxPerMs;
                const cellWidth = Math.max(2, (end - start) * pxPerMs);
                const described = contents.get(cell.key)!;
                const isSelected = cell === picked;
                const type = channel.kind || cell.cell.program?.kind;
                const kind = programKind({ kind: type });
                return (
                  <div
                    key={cell.key}
                    role="option"
                    data-cell={cell.key}
                    data-status={described.kind}
                    data-kind={kind === "other" ? undefined : kind}
                    tabIndex={cell === selected ? 0 : -1}
                    aria-selected={isSelected}
                    aria-label={described.label}
                    onClick={() => setSelectedKey(cell.key)}
                    onFocus={() => setSelectedKey(cell.key)}
                    className={guideCellClass({
                      status: described.kind,
                      kind,
                      // The row starts at now: its first cell is what is on.
                      onNow: cell === lane.cells[0],
                      selected: isSelected,
                    })}
                    style={{ left: left + 1, width: cellWidth - 2, top: 5, bottom: 5 }}
                  >
                    <GuideCellBody content={described} visibleWidth={cellWidth} compact={false} />
                  </div>
                );
              })}
            </div>
          </div>
        </div>
      </div>
      <div className="flex min-w-0 items-center gap-1">
        {/* One line: the picked program, or who takes the most of the channel. */}
        <p
          data-testid={picked && slot && content ? "preview-slot" : "preview-airtime"}
          aria-live="polite"
          className="flex min-h-5 min-w-0 flex-1 flex-wrap items-baseline gap-x-3 gap-y-0.5 px-1 text-xs"
        >
          {picked && slot && content ? (
            <>
              <span dir="auto" className="min-w-0 font-semibold">
                {content.kind === "program"
                  ? content.episode
                    ? content.title + SEPARATOR + content.episode
                    : content.title
                  : content.kind === "block"
                    ? content.title
                    : ""}
              </span>
              <span className="text-muted-foreground tabular-nums">
                {[
                  t("web.tv.cell.timeRange", content.times),
                  slotLength(picked.startMs, picked.endMs),
                  ...(slot.content_rating ? [slot.content_rating] : []),
                ].join(SEPARATOR)}
              </span>
            </>
          ) : (
            <span className="text-muted-foreground min-w-0 lg:truncate">{airtime}</span>
          )}
        </p>
        {/* To touch, a short program is too narrow a target: these reach each in turn. */}
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          className="shrink-0 lg:hidden"
          aria-label={t("web.admin.tv.builder.preview.previous")}
          disabled={at <= 0}
          onClick={() => pick(lane.cells[at - 1], false)}
        >
          <ChevronLeft className="no-mirror size-4" aria-hidden="true" />
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          className="shrink-0 lg:hidden"
          aria-label={t("web.admin.tv.builder.preview.next")}
          disabled={at >= lane.cells.length - 1}
          onClick={() => pick(lane.cells[picked ? at + 1 : at], false)}
        >
          <ChevronRight className="no-mirror size-4" aria-hidden="true" />
        </Button>
      </div>
    </div>
  );
}

function usePreviewQuery(key: string, body: string, enabled: boolean) {
  return useQuery({
    // A save changes what the channel goes on from, so it reads this again.
    queryKey: [...adminTvKeys.all(), key, body],
    queryFn: ({ signal }): Promise<AdminTvSchedulePreview> =>
      previewAdminTvScheduleRule(JSON.parse(body) as RulePreviewBody, { signal }),
    enabled,
    // A busy server says when to ask again; anything else is the server's answer.
    retry: (count, error) => isTvPreviewBusy(error) && count < PREVIEW_RETRIES,
    retryDelay: (_count, error) => v2RetryDelayMs(error, PREVIEW_RETRY_MS),
    staleTime: 30_000,
    gcTime: 60_000,
  });
}

/**
 * The live preview over the rules, as wide as they are: how many titles and files the draft
 * matches, how long they run and so how often they repeat, the split of
 * movies and episodes, and the next 24 hours as the channel's guide row.
 * Nothing is stored. While the admin edits, a cheap count answers first and
 * the schedule follows once they stop; what was shown stays until then,
 * faded, so that the rules under it keep their place.
 */
export function ChannelPreviewPane({
  draft,
  librariesGone,
  channelId,
  stored,
  firstSeed,
  guideMinSeconds,
  resaving,
  channel,
}: {
  draft: RuleDraft;
  /** Every library the draft names was deleted: there is nothing to preview until one is chosen. */
  librariesGone: boolean;
  channelId: string | undefined;
  stored: AdminTvScheduleRule | undefined;
  /** The shuffle order a channel's first rule is previewed and saved with. */
  firstSeed: number;
  /** The channel's minimum guide duration, so short programs merge as its guide merges them. */
  guideMinSeconds: number;
  /** The page offers to save the stored rule as it stands. */
  resaving: boolean;
  /** The channel as it is typed now, for the start of its row. */
  channel: PreviewChannel;
}) {
  const t = useT();
  const headingId = useId();
  const empty = librariesGone || selectsNothing(draft);
  // Asked for only once the admin has stopped changing the rule.
  const fullNow = JSON.stringify({
    ...rulePreviewBody(draft, stored, firstSeed, guideMinSeconds, resaving),
    ...(channelId ? { channel_id: channelId } : {}),
  });
  const full = useDebounce(fullNow, 700);
  const countNow = JSON.stringify(ruleCountBody(draft));
  const countBody = useDebounce(countNow, 250);
  const preview = usePreviewQuery("rulePreview", full, !empty && full === fullNow);
  // The count has a few places of its own and answers "busy" past them: it is asked again like the preview.
  const count = usePreviewQuery("ruleCount", countBody, !empty && countBody === countNow);
  const failure = preview.failureReason ?? preview.error;
  const busy = isTvPreviewBusy(failure);
  const current = !empty && full === fullNow ? preview.data : undefined;
  const [last, setLast] = useState(current);
  if (current && current !== last) setLast(current);
  if (empty && last) setLast(undefined);
  const data = current ?? last;
  const lane = useMemo(() => (data && data.slots.length > 0 ? previewLane(data) : null), [data]);
  const titles =
    current?.title_count ?? (countBody === countNow ? count.data?.title_count : undefined);
  const shown = data !== undefined && data.candidate_count > 0 && !preview.isError && !busy;
  const working = !empty && !current && !preview.isError;
  // On a phone the preview is one line until it is asked for.
  const [asked, setAsked] = useState(false);
  // What is wrong, or still to be done, is never folded away.
  const mustSay =
    empty || busy || preview.isError || Boolean(data && (!shown || data.truncated || data.capped));
  const unfolded = asked || mustSay;
  const facts = shown
    ? [
        t("web.admin.tv.builder.preview.titleCount", {
          count: data.title_count,
          count_text: formatCount(data.title_count),
        }),
        ...(data.candidate_count === data.title_count
          ? []
          : [
              t("web.admin.tv.builder.preview.itemCount", {
                count: data.candidate_count,
                count_text: formatCount(data.candidate_count),
              }),
            ]),
        data.first_repeat_seconds === undefined
          ? t("web.admin.tv.builder.preview.noRepeat")
          : t("web.admin.tv.builder.preview.firstRepeat", {
              title: data.first_repeat_title ?? "",
              length: spanText(t, data.first_repeat_seconds),
            }),
        t("web.admin.tv.builder.preview.length", { length: spanText(t, data.runtime_seconds) }),
      ]
    : [];
  // Movies alone take all of it: there is nothing to weigh.
  const airtime = data?.airtime.some((part) => part.title)
    ? t("web.admin.tv.builder.preview.airtime", {
        list: joinList(
          data.airtime.slice(0, 4).map((part) =>
            t("web.admin.tv.builder.preview.share", {
              title: part.title || t("web.admin.tv.builder.preview.movies"),
              share: percent(part.share),
            }),
          ),
        ),
      })
    : "";

  return (
    <section
      aria-labelledby={headingId}
      aria-busy={working}
      // In view while the settings under it change; a short window keeps its room for them.
      className="border-border bg-popover sticky top-2 z-20 grid min-w-0 grid-cols-[minmax(0,1fr)] content-start gap-2 rounded-2xl border p-3 shadow-lg max-lg:top-[calc(var(--impersonation-banner-height)+4.5rem)] sm:px-4 [@media(max-height:640px)]:static"
    >
      <div className="flex min-w-0 items-center gap-x-4 gap-y-1">
        <h2 id={headingId} className="shrink-0 text-base font-semibold max-sm:sr-only">
          {t("web.admin.tv.builder.preview.heading")}
        </h2>
        {shown ? (
          <p
            data-testid="preview-facts"
            className={cn(
              "text-muted-foreground min-w-0 flex-1 text-xs transition-opacity lg:truncate",
              !unfolded && "max-lg:line-clamp-2",
              working && "opacity-50",
            )}
          >
            {facts.join(SEPARATOR)}
          </p>
        ) : null}
        {/* Read out once the debounced request answers, not on every keystroke. */}
        <p
          role="status"
          className={cn(
            "text-muted-foreground shrink-0 text-xs",
            !working && (shown || data?.candidate_count === 0) && "sr-only",
            !shown && "flex-1",
          )}
        >
          {empty
            ? ""
            : working && shown
              ? t("web.admin.tv.builder.preview.updating")
              : titles !== undefined
                ? t("web.admin.tv.builder.preview.titles", {
                    count: titles,
                    count_text: formatCount(titles),
                  })
                : t("web.admin.tv.rule.preview.loading")}
        </p>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className={cn("ms-auto lg:hidden", mustSay && "hidden")}
          aria-expanded={unfolded}
          aria-controls={`${headingId}-body`}
          onClick={() => setAsked(!asked)}
        >
          {unfolded
            ? t("web.admin.tv.builder.preview.hide")
            : t("web.admin.tv.builder.preview.show")}
        </Button>
      </div>
      <div id={`${headingId}-body`} className={cn("min-w-0", !unfolded && "max-lg:hidden")}>
        {empty ? (
          <div data-testid="preview-empty" className="text-muted-foreground space-y-1 py-3 text-sm">
            <p className="text-foreground font-medium">
              {t("web.admin.tv.builder.preview.emptyTitle")}
            </p>
            <p>{t("web.admin.tv.builder.preview.emptyHelp")}</p>
          </div>
        ) : busy ? (
          preview.isError ? (
            // The retries are spent: nothing is on its way any more.
            <div role="alert" className="space-y-2 text-sm">
              <p>{t("web.admin.tv.rule.preview.stillBusy")}</p>
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() => void preview.refetch()}
              >
                {t("web.admin.tv.rule.preview.tryAgain")}
              </Button>
            </div>
          ) : (
            <p role="status" className="text-sm">
              {t("web.admin.tv.rule.preview.busy", {
                seconds: Math.ceil(v2RetryDelayMs(failure, PREVIEW_RETRY_MS) / 1000),
              })}
            </p>
          )
        ) : preview.isError ? (
          <div role="alert" className="space-y-2 text-sm">
            <p className="text-destructive">
              {readableErrorText(preview.error, t("web.admin.tv.rule.preview.failed"))}
            </p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={() => void preview.refetch()}
            >
              {t("web.admin.tv.rule.preview.tryAgain")}
            </Button>
          </div>
        ) : !data ? (
          <p className="text-muted-foreground py-3 text-sm">
            {t("web.admin.tv.rule.preview.loading")}
          </p>
        ) : data.candidate_count === 0 ? (
          <div
            data-testid="preview-nothing"
            role="status"
            className="border-warning/40 bg-warning/10 flex items-start gap-2.5 rounded-xl border p-3 text-sm"
          >
            <TriangleAlert className="text-warning mt-0.5 size-4 shrink-0" aria-hidden="true" />
            <div className="space-y-1">
              <p className="font-medium">{t("web.admin.tv.builder.preview.nothingTitle")}</p>
              <p>
                {data.title_count > 0
                  ? t("web.admin.tv.builder.preview.nothingNoFiles")
                  : t("web.admin.tv.builder.preview.nothingFix")}
              </p>
            </div>
          </div>
        ) : (
          <>
            {data.truncated ? (
              <div
                data-testid="preview-over-limit"
                role="status"
                className="border-warning/40 bg-warning/10 flex items-start gap-2.5 rounded-xl border p-3 text-sm"
              >
                <TriangleAlert className="text-warning mt-0.5 size-4 shrink-0" aria-hidden="true" />
                <div className="space-y-1">
                  <p className="font-medium">
                    {t("web.admin.tv.builder.preview.overLimitTitle", {
                      limit: formatCount(FILE_LIMIT),
                    })}
                  </p>
                  {data.total_title_count !== undefined ? (
                    <p>
                      {t("web.admin.tv.builder.preview.overLimitTitles", {
                        count: data.total_title_count,
                        count_text: formatCount(data.total_title_count),
                      })}
                    </p>
                  ) : null}
                  <p>{t("web.admin.tv.builder.preview.overLimitNote")}</p>
                </div>
              </div>
            ) : null}
            {data.capped ? (
              <p role="status" className="text-warning text-sm">
                {t("web.admin.tv.warning.scheduleCapped")}
              </p>
            ) : null}
            {lane ? (
              <div className={cn("min-w-0 transition-opacity", working && "opacity-50")}>
                <GuideLane lane={lane} channel={channel} airtime={airtime} />
              </div>
            ) : null}
          </>
        )}
      </div>
    </section>
  );
}

/** A short sample uses the same guide cells, clock and keyboard controls as the full preview. */
export function SampleSchedulePane({
  name,
  data,
  error,
  onRetry,
  invalidOrder,
  missingContent,
}: {
  name: string;
  data?: PersonalPreview;
  error: Error | null;
  onRetry: () => void;
  invalidOrder: boolean;
  missingContent: boolean;
}) {
  const t = useT();
  return (
    <div className="surface-panel grid min-w-0 grid-cols-1 gap-2 rounded-2xl p-4 text-sm">
      <h2 className="text-base font-semibold">{t("web.admin.tv.builder.preview.heading")}</h2>
      {invalidOrder || missingContent || !name ? (
        <p className="text-muted-foreground">
          {invalidOrder
            ? t("web.admin.tv.builder.save.cannotOrder")
            : missingContent
              ? t("web.admin.tv.builder.preview.pickHelp")
              : t("web.admin.tv.builder.save.needsName")}
        </p>
      ) : error ? (
        <div role="alert" className="flex flex-wrap items-center gap-2">
          <span>{readableErrorText(error, t("web.admin.tv.rule.preview.failed"))}</span>
          <Button type="button" variant="outline" size="sm" onClick={onRetry}>
            {t("common.retry")}
          </Button>
        </div>
      ) : !data ? (
        <p role="status">{t("web.admin.tv.rule.preview.loading")}</p>
      ) : data.slots.length === 0 || data.title_count === 0 ? (
        <p role="status">{t("web.admin.tv.builder.preview.nothingHelp")}</p>
      ) : (
        <Sample name={name} preview={data} />
      )}
    </div>
  );
}

function Sample({ name, preview }: { name: string; preview: PersonalPreview }) {
  const t = useT();
  const lane = previewLane({
    from: preview.slots[0]!.start_at,
    to: preview.slots.at(-1)!.end_at,
    slots: preview.slots.map((slot) => ({ ...slot, kind: "program", program_count: 1 })),
  });
  return (
    <>
      <GuideLane
        channel={{ name, kind: "" }}
        lane={lane}
        sample
        airtime={t("web.admin.tv.builder.preview.titleCount", {
          count: preview.title_count,
          count_text: formatCount(preview.title_count),
        })}
      />
      <p className="text-muted-foreground text-xs">{t("web.tv.personal.estimatedTimes")}</p>
    </>
  );
}
