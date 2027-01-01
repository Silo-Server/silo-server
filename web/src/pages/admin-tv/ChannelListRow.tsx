import type { ComponentProps, CSSProperties, MouseEvent, ReactNode } from "react";
import {
  ArrowUpDown,
  ChevronRight,
  Copy,
  Ellipsis,
  GripVertical,
  RotateCcw,
  Settings,
} from "lucide-react";
import { Link } from "react-router";

import type { AdminTvChannel, AdminTvCollection } from "@/api/v2/adminTv";
import { BulkSelectionCheckbox } from "@/components/BulkSelectionCheckbox";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { numberText, useT, type Translate } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { LIST_CELL, LIST_HEAD_ROW, LIST_PANEL, LIST_ROW } from "./channelListLayout";
import type { Airing } from "./useLineupPrograms";
import { liveStateText, NO_NUMBER, scheduleFacts } from "./tvText";

const TABLE = `${LIST_PANEL} @min-[48rem]/channels:grid-cols-[0.25rem_1.25rem_fit-content(7rem)_minmax(0,1.4fr)_minmax(0,1fr)_minmax(0,0.9fr)_minmax(0,0.9fr)_minmax(0,0.7fr)_auto_0.25rem]`;
const KIND =
  "text-foreground font-medium before:text-muted-foreground before:me-1.5 before:inline-block before:size-2 before:align-[0.05em] before:content-['']";
const LIVE_KIND = `${KIND} before:rounded-full before:bg-current`;
const SCHEDULED_KIND = `${KIND} before:rounded-[2px] before:border before:border-current`;
const CHIP =
  "border-border text-muted-foreground hover:text-foreground focus-visible:ring-ring/60 min-w-0 truncate rounded-md border px-2 py-0.5 text-xs outline-none focus-visible:ring-2";
/** Two named chips share a line; one alone may take the whole width. */
const SHARED_CHIP = `${CHIP} max-w-[calc(50%-0.125rem)]`;
const ONLY_CHIP = `${CHIP} max-w-full`;
const SEP = " · ";

/** At most this many collections are named on a row; the rest are behind "+N". */
const SHOWN_COLLECTIONS = 3;

/** Collection names by id, built once for each list of collections. */
const namesOf = new WeakMap<readonly AdminTvCollection[], Map<string, string>>();
function collectionNames(collections: readonly AdminTvCollection[] | undefined) {
  if (!collections) return undefined;
  let names = namesOf.get(collections);
  if (!names) {
    names = new Map(collections.map((collection) => [collection.id, collection.name]));
    namesOf.set(collections, names);
  }
  return names;
}

/**
 * The admin channel list: a table with a header naming its columns. `busy`
 * says the rows shown are not yet the ones asked for.
 */
export function ChannelTable({ busy, children }: { busy: boolean; children: ReactNode }) {
  const t = useT();
  const sr = (text: string) => <span className="sr-only">{text}</span>;
  return (
    <div
      role="table"
      aria-label={t("web.admin.tv.channels.title")}
      aria-busy={busy}
      className={TABLE}
    >
      <div role="row" className={LIST_HEAD_ROW}>
        <span role="columnheader" className={LIST_CELL.first}>
          {sr(t("web.admin.tv.channels.column.select"))}
        </span>
        <span role="columnheader">
          <span aria-hidden="true">{t("web.admin.tv.channels.column.number")}</span>
          {sr(t("web.admin.tv.channels.column.numberName"))}
        </span>
        <span role="columnheader">{t("web.admin.tv.channels.column.channel")}</span>
        <span role="columnheader">{t("web.admin.tv.channels.column.type")}</span>
        <span role="columnheader">{t("web.admin.tv.channels.column.collections")}</span>
        <span role="columnheader">{t("web.admin.tv.setup.now")}</span>
        <span role="columnheader">{t("web.admin.tv.setup.status")}</span>
        <span role="columnheader">{sr(t("web.admin.tv.channels.column.actions"))}</span>
      </div>
      {children}
    </div>
  );
}

/** A warning is read whole: it wraps inside its cell and never runs into the next column. */
const WARNING = "text-warning-label max-w-full text-start underline";

/** What in a row does something of its own when pressed, and the row's end, which opens the channel. */
const OWN_PRESS = "a, button, input, [data-row-end]";

/** What makes a row one that is dragged: from its handle, or by the keyboard on it. */
interface RowDrag {
  ref: (node: HTMLElement | null) => void;
  style: CSSProperties;
  /** It is under the pointer now, or goes with the row that is. */
  lifted: boolean;
  handle: ComponentProps<"button">;
}

/** What a row is while a place is picked for channels. */
export interface RowPlacing {
  /** It is one of those being moved. */
  moving: boolean;
  /** Puts them after it. Left out where it has no number to go by. */
  onPlace?: () => void;
}

/**
 * One channel of the admin channel list: a press anywhere on it ticks it, but
 * at its end. While a place is picked for channels, a press picks it.
 */
export function ChannelRow({
  channel,
  collections,
  selected,
  selectable,
  onSelect,
  onDuplicate,
  onNumber,
  onSourceNumber,
  placing,
  drag,
  airing,
  unavailable,
  busy,
}: {
  channel: AdminTvChannel;
  collections: readonly AdminTvCollection[] | undefined;
  selected: boolean;
  selectable: boolean;
  /** `extendRange` when Shift was held: every row from the last one ticked. */
  onSelect: (on: boolean, extendRange: boolean) => void;
  onDuplicate: () => void;
  /** Starts moving it. */
  onNumber: () => void;
  /** Gives it back its source's number. Left out where it has that. */
  onSourceNumber?: () => void;
  placing?: RowPlacing;
  drag?: RowDrag;
  /** What is on it now: null for nothing, undefined while that is not known. */
  airing?: Airing | null;
  unavailable?: string;
  /** An action of the list is running: no second one starts. */
  busy: boolean;
}) {
  const t = useT();
  const warnings = channel.live
    ? liveStateText(t, channel.live)
    : !channel.schedule_rule
      ? [t("web.admin.tv.builder.list.stateNoRule")]
      : [];
  const available = channel.enabled && !warnings.length && !unavailable;
  const href = `/admin/live/channels/${encodeURIComponent(channel.id)}`;
  const press = (event: MouseEvent<HTMLDivElement>) => {
    const target = event.target;
    // A menu or a list opened from the row is drawn elsewhere on the page.
    if (!(target instanceof Element) || !event.currentTarget.contains(target)) return;
    if (target.closest(OWN_PRESS)) return;
    if (placing) return placing.onPlace?.();
    if (!selectable) return;
    // Text dragged over, to copy it, is not a press.
    if (window.getSelection()?.type === "Range" && !event.shiftKey) return;
    onSelect(!selected, event.shiftKey);
  };
  return (
    // For a mouse and touch; the keyboard and a screen reader have the row's own checkbox.
    <div
      role="row"
      ref={drag?.ref}
      style={drag?.style}
      className={cn(
        LIST_ROW,
        (placing ? placing.onPlace : selectable) && "cursor-pointer",
        (placing ? placing.moving : selected) && "bg-accent/50",
        drag?.lifted && "opacity-40",
      )}
      onClick={press}
      // Shift takes a range of rows, not the text between them.
      onMouseDown={(event) => event.shiftKey && event.preventDefault()}
    >
      <span role="cell" className={LIST_CELL.select}>
        {placing ? null : (
          <BulkSelectionCheckbox
            label={t("web.admin.tv.channels.bulk.selectOne", { name: channel.name })}
            selected={selected}
            // One edit carries no more: the box says it cannot be ticked.
            disabled={!selectable}
            onSelectionChange={onSelect}
          />
        )}
      </span>
      <span role="cell" className={LIST_CELL.number} title={channel.number ?? undefined}>
        {drag ? (
          <button
            type="button"
            {...drag.handle}
            disabled={busy}
            aria-label={t("web.admin.tv.channels.arrange.grip", { name: channel.name })}
            className="text-muted-foreground hover:bg-accent focus-visible:bg-accent focus-visible:ring-ring/60 -ms-1.5 me-0.5 cursor-grab touch-none rounded-md p-1.5 align-middle outline-none select-none focus-visible:ring-2 active:cursor-grabbing disabled:cursor-default disabled:opacity-50"
          >
            <GripVertical className="size-4" aria-hidden="true" />
          </button>
        ) : null}
        {channel.number ?? NO_NUMBER}
      </span>
      <div role="cell" className={LIST_CELL.channel}>
        {/* The logo has a column of its own in the cell, so it never stands alone above the name. */}
        <ChannelBadge channel={channel} size="md" className="w-12 @min-[48rem]/channels:w-14" />
        <div className="min-w-0">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span
              dir="auto"
              data-testid="channel-name"
              title={channel.name}
              className="min-w-0 truncate text-sm font-medium"
            >
              {channel.name}
            </span>
            {channel.callsign ? (
              <span
                className="text-muted-foreground min-w-0 truncate text-xs"
                title={channel.callsign}
              >
                {channel.callsign}
              </span>
            ) : null}
            {channel.content_rating ? (
              <Badge variant="outline" className="max-w-full" title={channel.content_rating}>
                <span className="truncate">{channel.content_rating}</span>
              </Badge>
            ) : null}
          </div>
        </div>
      </div>
      {channelType(t, channel)}
      <div
        role="cell"
        className={cn(LIST_CELL.collections, channel.collection_ids.length === 0 && LIST_CELL.none)}
        data-label={t("web.admin.tv.channels.column.collections")}
      >
        {channelCollections(t, channel.collection_ids, collectionNames(collections))}
      </div>
      <div role="cell" className={LIST_CELL.now}>
        {available && airing ? (
          <>
            <span dir="auto" className="block truncate" title={airing.title}>
              {airing.title}
            </span>
            <div
              aria-hidden="true"
              className="bg-muted mt-1.5 h-1 max-w-40 overflow-hidden rounded-full"
            >
              <div
                className="bg-muted-foreground h-full rounded-full"
                style={{ width: `${airing.progress * 100}%` }}
              />
            </div>
          </>
        ) : available && airing === undefined ? null : (
          <span className="text-muted-foreground hidden @min-[48rem]/channels:inline">
            {NO_NUMBER}
          </span>
        )}
      </div>
      <div role="cell" className={LIST_CELL.status}>
        {(available || !channel.enabled) && (
          <span className={available ? "text-emerald-400" : "text-muted-foreground"}>
            <span
              aria-hidden="true"
              className="me-1.5 inline-block size-1.5 rounded-full bg-current align-middle"
            />
            {t(
              channel.enabled
                ? "web.admin.tv.channels.state.on"
                : "web.admin.tv.channels.state.off",
            )}
          </span>
        )}
        {channel.shares_number && !placing ? (
          <button type="button" className={WARNING} disabled={busy} onClick={onNumber}>
            {t("web.admin.tv.channels.sharesNumber")}
          </button>
        ) : null}
        {unavailable && (
          <Link className={WARNING} to="/admin/settings/live-tv">
            {unavailable}
          </Link>
        )}
        {warnings.map((text) => (
          <Link
            key={text}
            className={WARNING}
            to={
              channel.live
                ? `/admin/live/sources/${encodeURIComponent(channel.live.source.id)}`
                : href
            }
          >
            {text}
          </Link>
        ))}
      </div>
      {/* Edit is always last and at the end, so it stays put. */}
      <div role="cell" data-row-end="" className={cn(LIST_CELL.actions, "cursor-default")}>
        {placing ? (
          placing.moving ? (
            <Badge variant="secondary">{t("web.admin.tv.channels.arrange.movingTag")}</Badge>
          ) : placing.onPlace ? (
            <Button
              type="button"
              variant="outline"
              size="sm"
              aria-label={t("web.admin.tv.channels.arrange.afterOf", { name: channel.name })}
              onClick={placing.onPlace}
            >
              {t("web.admin.tv.channels.arrange.placeAfter")}
            </Button>
          ) : null
        ) : (
          <>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  disabled={busy}
                  aria-label={t("web.admin.tv.channels.moreActions", { name: channel.name })}
                >
                  <Ellipsis className="size-4" aria-hidden="true" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem asChild>
                  <Link to={href}>
                    <Settings aria-hidden="true" />
                    {t("web.admin.tv.channels.settings")}
                  </Link>
                </DropdownMenuItem>
                <DropdownMenuItem onSelect={onNumber}>
                  <ArrowUpDown aria-hidden="true" />
                  {t("web.admin.tv.channels.arrange.moveOne")}
                </DropdownMenuItem>
                {onSourceNumber ? (
                  <DropdownMenuItem onSelect={onSourceNumber}>
                    <RotateCcw aria-hidden="true" />
                    {t("web.admin.tv.channels.arrange.source")}
                  </DropdownMenuItem>
                ) : null}
                {/* A live channel plays its source: there is no schedule to copy. */}
                {channel.live ? null : (
                  <DropdownMenuItem onSelect={onDuplicate}>
                    <Copy aria-hidden="true" />
                    {t("web.admin.tv.builder.list.duplicate")}
                  </DropdownMenuItem>
                )}
              </DropdownMenuContent>
            </DropdownMenu>
            <Button asChild variant="ghost" size="icon-sm">
              <Link
                to={href}
                aria-label={t("web.admin.tv.builder.list.editOf", { name: channel.name })}
              >
                <ChevronRight className="size-4 rtl:rotate-180" aria-hidden="true" />
              </Link>
            </Button>
          </>
        )}
      </div>
    </div>
  );
}

/**
 * What kind of channel this is, by a mark and a word (a filled dot for
 * live, a hollow square for scheduled), then what it plays: a live
 * channel's source, isolated so its own direction cannot move the
 * separator, with its group there on a line of its own; for a scheduled channel how far it is scheduled, or why it is
 * not. What its rule matched and when its schedule was built are in the
 * tooltip, and on its page. A source name can be long, but let a schedule
 * date wrap in full.
 */
function channelType(t: Translate, channel: AdminTvChannel) {
  const live = channel.live;
  const kind = live
    ? t("web.admin.tv.channels.type.live")
    : t("web.admin.tv.channels.type.scheduled");
  const group = live?.source_group;
  const known = live ? [live.source.name, ...(group ? [group] : [])] : scheduleFacts(t, channel);
  // Of a built schedule the last fact is how far it reaches, which says
  // "scheduled" itself. The tooltip leads with what it plays, and ends with when it was built.
  const built = !live && channel.schedule_rule && channel.schedule.built_at;
  const facts = built ? [...known.slice(1), ...known.slice(0, 1)] : known;
  // The day is enough to scan the list by; the tooltip has the time.
  const until = channel.schedule.horizon_at
    ? t("web.admin.tv.channels.status.horizon", { when: formatDate(channel.schedule.horizon_at) })
    : known.at(-1);
  return (
    <div role="cell" className={LIST_CELL.type} title={[kind, ...facts].join(SEP)}>
      <p className={live ? "line-clamp-2" : undefined}>
        <span className={live ? LIVE_KIND : SCHEDULED_KIND}>{built ? until : kind}</span>
        {built ? null : (
          <>
            {SEP}
            {live ? <bdi>{live.source.name}</bdi> : facts.join(SEP)}
          </>
        )}
      </p>
      {group ? (
        <p dir="auto" className="truncate">
          {group}
        </p>
      ) : null}
    </div>
  );
}

/**
 * The collections a channel is in, as links. The first three are named;
 * past them a "+N" button opens a list of the rest, as links too. None is
 * a quiet dash, said in words to a screen reader.
 */
function channelCollections(
  t: Translate,
  ids: readonly string[],
  names: Map<string, string> | undefined,
) {
  if (ids.length === 0)
    return (
      <>
        <span aria-hidden="true" className="text-muted-foreground text-xs">
          {NO_NUMBER}
        </span>
        <span className="sr-only">{t("web.admin.tv.channels.noCollections")}</span>
      </>
    );
  const name = (id: string) =>
    names?.get(id) ?? t("web.admin.tv.channels.collectionFallback", { id });
  const link = (id: string, className: string) => {
    const label = name(id);
    return (
      <Link
        key={id}
        to={`/admin/live/collections/${encodeURIComponent(id)}`}
        dir="auto"
        title={label}
        className={className}
      >
        {label}
      </Link>
    );
  };
  const shown = ids.slice(0, SHOWN_COLLECTIONS);
  const rest = ids.slice(SHOWN_COLLECTIONS);
  const chip = ids.length === 1 ? ONLY_CHIP : SHARED_CHIP;
  const more = t("web.admin.tv.channels.moreCollections.label", {
    count: rest.length,
    count_text: numberText(rest.length),
  });
  return (
    <span className="flex min-w-0 flex-1 flex-wrap items-center gap-1">
      {shown.map((id) => link(id, chip))}
      {rest.length > 0 ? (
        <Popover>
          <PopoverTrigger asChild>
            <Button
              type="button"
              variant="outline"
              size="xs"
              aria-label={more}
              className="border-dashed tabular-nums"
            >
              {t("web.admin.tv.channels.moreCollections.count", {
                count_text: numberText(rest.length),
              })}
            </Button>
          </PopoverTrigger>
          <PopoverContent
            aria-label={more}
            className={`w-auto max-w-72 min-w-0 p-2 ${TOUCH_TARGETS}`}
          >
            <ul className="flex flex-col gap-1">
              {rest.map((id) => (
                <li key={id} className="flex">
                  {link(id, ONLY_CHIP)}
                </li>
              ))}
            </ul>
          </PopoverContent>
        </Popover>
      ) : null}
    </span>
  );
}
