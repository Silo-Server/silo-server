import { memo, useRef, useState, type PointerEvent } from "react";
import { CircleOff, Info } from "lucide-react";
import type { TVChannel, TVProgramSummary } from "@/api/v2/tv";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { useAppLanguage, useT } from "@/i18n";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { programKind } from "@/lib/tv/programKind";
import type { GuideCell, GuideRow } from "@/lib/tv/guide";
import { fromColumn } from "@/lib/tv/guideColumn";
import { useUnplayable } from "@/lib/tv/unplayable";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { ChannelNumber } from "./ChannelNumber";
import { channelName, SEPARATOR, watchLabel } from "./channelName";
import { FavoriteToggle } from "./FavoriteToggle";
import { cellTextIsCut, describeGuideCell, MIN_TIME_WIDTH } from "./guideCell";
import { GuideCellBodyView } from "./GuideCellBody";
import { guideCellClass } from "./guideCellClass";

/** Where keyboard focus is inside the grid. */
export type ActiveCell =
  | { channelId: string; kind: "channel" | "favorite" }
  | { channelId: string; kind: "cell"; cellKey: string };

export interface RowHandlers {
  focus: (active: ActiveCell) => void;
  pick: (row: GuideRow, cell: GuideCell) => void;
  tune: (channel: TVChannel) => void;
  toggleFavorite: (channel: TVChannel) => void;
  /** A mouse is over a cell's info mark, at `x` on the screen; null once it leaves it. Absent where there is no mark. */
  hover?: (over: GuideHover | null) => void;
}

/** The cell whose info mark a mouse is over, with what its details are drawn from. */
export interface GuideHover {
  row: GuideRow;
  cell: GuideCell;
  summaries: Record<string, TVProgramSummary>;
  element: HTMLElement;
  x: number;
}

interface GuideRowViewProps {
  row: GuideRow;
  index: number;
  top: number;
  height: number;
  /** The half-open range of the row's cells that are in or near the viewport. */
  from: number;
  to: number;
  /** The grid's tab stop, when it is in this row. */
  tabStopId: string | null;
  /** The selected cell's key, when it is in this row. */
  selectedKey: string | null;
  viewportLeft: number;
  nowMs: number;
  guideStartMs: number;
  summaries: Record<string, TVProgramSummary>;
  timeZone: string;
  pxPerMs: number;
  laneWidth: number;
  wide: boolean;
  compact: boolean;
  handlers: RowHandlers;
}

/**
 * One cell of a row. Only the cell the channel column cuts changes while the
 * guide moves sideways, and only the one on now as time passes: the others
 * keep what they drew.
 */
const GuideCellView = memo(function GuideCellView({
  row,
  cell,
  left,
  width,
  inset,
  textShift,
  onNow,
  past,
  elapsed,
  selected,
  tabStop,
  summaries,
  timeZone,
  wide,
  compact,
  handlers,
}: {
  row: GuideRow;
  cell: GuideCell;
  left: number;
  width: number;
  inset: number;
  /** How much of the cell the channel column covers; its text starts after that. */
  textShift: number;
  onNow: boolean;
  past: boolean;
  /** How much of the cell on now has played, in percent; 0 for any other. */
  elapsed: number;
  selected: boolean;
  tabStop: boolean;
  summaries: Record<string, TVProgramSummary>;
  timeZone: string;
  wide: boolean;
  compact: boolean;
  handlers: RowHandlers;
}) {
  const t = useT();
  useAppLanguage();
  useDateTimeFormat();
  const { channel } = row;
  const content = describeGuideCell(cell, { t, summaries, onNow, timeZone });
  const described = content.kind === "program" || content.kind === "block";
  const kind = programKind(cell.cell.program);
  const visibleWidth = width - textShift;
  const info =
    !handlers.hover || !described
      ? undefined
      : visibleWidth < MIN_TIME_WIDTH
        ? "middle"
        : compact
          ? "end"
          : "corner";
  const hoverOver = (event: PointerEvent<HTMLElement>) => {
    const element = event.currentTarget.closest<HTMLElement>('[role="gridcell"]');
    if (event.pointerType !== "mouse" || !element) return;
    handlers.hover?.({ row, cell, summaries, element, x: event.clientX });
  };
  return (
    <div
      role="gridcell"
      data-guide-id={`cell:${cell.key}`}
      data-status={content.kind}
      // What the program is, for a guide tinted by type; a cell of no known kind has none.
      data-kind={kind === "other" ? undefined : kind}
      tabIndex={tabStop ? 0 : -1}
      aria-selected={selected}
      aria-label={content.label}
      onFocus={() => handlers.focus({ channelId: channel.id, kind: "cell", cellKey: cell.key })}
      onClick={() => handlers.pick(row, cell)}
      onDoubleClick={() => handlers.tune(channel)}
      className={cn(
        "group/cell",
        guideCellClass({ status: content.kind, kind, onNow, past, selected }),
      )}
      style={{ left: left + 1, width: width - 2, top: inset, bottom: inset }}
    >
      {/* The tooltip is on what the cell shows, not on the cell: a
          cell's own would be read aloud a second time, as a
          description that copies its name. */}
      <div
        data-testid="guide-cell-text"
        className={cn("relative h-full", info === "middle" && "group-hover/cell:opacity-25")}
        style={{ marginLeft: textShift }}
        title={cellTextIsCut(content, visibleWidth, compact) ? content.label : undefined}
      >
        <GuideCellBodyView
          t={t}
          content={content}
          visibleWidth={visibleWidth}
          compact={compact}
          // A picture only in the cell the viewer picked: a row of them is a lot to take in.
          thumbnails={wide && selected}
          onNow={onNow}
          info={info !== undefined && info !== "middle"}
        />
      </div>
      {/* The way to a card of the program's details, for a mouse: the
          keyboard and touch have them in the panel. It keeps to the
          end of the part of the cell on screen, beside the times, where
          the title's badge never is. A cell too small for that shows
          the mark in its middle, over the little text it has. */}
      {info ? (
        <span
          aria-hidden="true"
          className={cn(
            "pointer-events-none absolute inset-y-0 end-0 hidden group-hover/cell:flex",
            info === "middle"
              ? "items-center justify-center"
              : info === "end"
                ? "items-center justify-end px-1"
                : "items-end justify-end p-1",
          )}
          style={{ left: textShift }}
        >
          <span
            data-testid="guide-cell-info"
            data-guide-info=""
            className="bg-surface-raised text-muted-foreground hover:text-foreground border-border pointer-events-auto sticky end-1 flex h-[22px] w-[22px] max-w-full cursor-help items-center justify-center rounded-full border shadow-sm"
            onPointerEnter={hoverOver}
            onPointerMove={hoverOver}
            onPointerLeave={() => handlers.hover?.(null)}
            // Asking what it is picks nothing and tunes nothing. In a cell
            // it all but fills, a press is still the cell's.
            onClick={(event) => info !== "middle" && event.stopPropagation()}
            onDoubleClick={(event) => info !== "middle" && event.stopPropagation()}
          >
            <Info className="size-3.5 shrink-0" />
          </span>
        </span>
      ) : null}
      {/* How far a program on now has played: a line along its foot. The
          cell itself is one shade, whatever part of it is over. */}
      {described && onNow ? (
        <span
          aria-hidden="true"
          data-testid="guide-cell-elapsed"
          className="absolute bottom-0 h-0.5 bg-[var(--channel-accent,var(--primary))]"
          style={{ left: 0, width: `${elapsed}%` }}
        />
      ) : null}
    </div>
  );
});

/**
 * One channel's row. It redraws when something it shows changes, not when
 * focus or the selection moves between two other rows: that is what keeps an
 * arrow key cheap in a long lineup.
 */
export const GuideRowView = memo(function GuideRowView({
  row,
  index,
  top,
  height,
  from,
  to,
  tabStopId,
  selectedKey,
  viewportLeft,
  nowMs,
  guideStartMs,
  summaries,
  timeZone,
  pxPerMs,
  laneWidth,
  wide,
  compact,
  handlers,
}: GuideRowViewProps) {
  const t = useT();
  useAppLanguage();
  const channel = row.channel;
  const unplayable = useUnplayable(channel);
  const unplayableText = unplayable ? t("web.tv.live.unplayable") : "";
  const name = channelName(channel);
  const channelId = `channel:${channel.id}`;
  const favoriteId = `favorite:${channel.id}`;

  let cells = row.cells.slice(from, to);
  // The tab stop's cell stays mounted when it is scrolled out sideways.
  if (tabStopId?.startsWith("cell:")) {
    const keptKey = tabStopId.slice("cell:".length);
    const kept = row.cells.find((cell) => cell.key === keptKey);
    if (kept && !cells.includes(kept)) cells = [...cells, kept];
  }
  // At phone width the tile sits over the name, and the star beside the tile,
  // so the name keeps the column's width. A compact row has one line for both.
  const stacked = !wide && !compact;
  // A roomy row leaves air above and under its cells; a compact one is the dense option.
  const inset = compact || height <= 60 ? 4 : 8;
  // Whether the name is cut, read when a pointer or the keyboard comes to
  // the row: no row watches its own size. A cut name has its tooltip for a
  // pointer, and is shown whole beside the row while it has keyboard focus.
  const nameRef = useRef<HTMLSpanElement>(null);
  const [cut, setCut] = useState(false);
  const [focused, setFocused] = useState(false);
  // A press comes before the focus it gives: that focus is not the keyboard's.
  const pressed = useRef(false);
  const readCut = () => {
    const shown = nameRef.current;
    if (!shown) return;
    setCut(
      shown.scrollHeight > shown.clientHeight + 1 || shown.scrollWidth > shown.clientWidth + 1,
    );
  };

  return (
    <div
      role="row"
      aria-rowindex={index + 2}
      data-channel-color={knownChannelColor(channel.color)}
      className="border-border/70 absolute flex border-b"
      style={{ top, left: 0, height, width: fromColumn(laneWidth) }}
    >
      <div
        role="rowheader"
        // Named by the channel: its number, when it has one, its whole name, and that it cannot play.
        aria-label={unplayable ? name + SEPARATOR + unplayableText : name}
        className={cn(
          "bg-card border-border sticky z-20 flex shrink-0 items-center gap-1 border-e",
          stacked ? "px-[4px]" : "ps-1.5 pe-1",
        )}
        style={{ left: 0, width: fromColumn() }}
      >
        <button
          type="button"
          data-guide-id={channelId}
          tabIndex={tabStopId === channelId ? 0 : -1}
          onFocus={() => {
            handlers.focus({ channelId: channel.id, kind: "channel" });
            readCut();
            setFocused(!pressed.current);
            pressed.current = false;
          }}
          onPointerDown={() => {
            pressed.current = true;
          }}
          onBlur={() => setFocused(false)}
          onMouseEnter={readCut}
          onKeyDown={(event) => {
            // Escape puts the whole name away, and nothing else with the same
            // press; the grid's own keys go on to the grid.
            if (event.key !== "Escape" || !cut || !focused) return;
            event.preventDefault();
            setFocused(false);
          }}
          onClick={() => handlers.tune(channel)}
          aria-label={watchLabel(t, name, unplayable)}
          className={cn(
            "hover:bg-accent focus-visible:ring-ring flex min-w-0 flex-1 rounded-lg text-start outline-none focus-visible:ring-2",
            stacked ? "flex-col justify-center gap-[2px]" : "items-center gap-2 px-1.5",
          )}
          style={{ height: height - (stacked ? 4 : 2 * inset) }}
        >
          {/* The number first, in a column of its own set to its right edge;
              then the logo; then the name. At desktop width a channel with
              no number keeps the number's place when the lineup has any, so
              every logo and name starts on one line down the grid. */}
          {stacked ? (
            // A phone's roomy row: the number and the logo on one line, the name
            // under them. The number is always whole: beside one too long for
            // both, the logo wraps to a second line, which is cut off.
            <span className="flex h-6 min-w-0 flex-wrap content-start gap-x-1 overflow-hidden pe-7">
              <ChannelNumber number={channel.number} className="min-w-0 text-xs leading-6" />
              <ChannelBadge
                channel={channel}
                size="sm"
                className={cn("size-6 text-[0.5625rem]", unplayable && "opacity-50 grayscale")}
              />
            </span>
          ) : (
            <>
              <ChannelNumber
                number={channel.number}
                aligned={wide}
                className={wide ? undefined : "min-w-0 text-xs"}
              />
              {/* A compact row at phone width has no room for the tile beside
                  the name; the name is what tells the channels apart. */}
              {wide ? (
                <ChannelBadge
                  channel={channel}
                  size={compact ? "sm" : "md"}
                  className={unplayable ? "opacity-50 grayscale" : undefined}
                />
              ) : null}
            </>
          )}
          {/* Two lines where the row has the height for them: names of one
              source often differ only after a long shared start. */}
          <span
            className={cn(
              "flex min-w-0 font-semibold",
              compact ? "flex-1 items-center gap-1.5" : "flex-col",
              stacked ? "w-full shrink-0" : "flex-1",
              unplayable && "text-muted-foreground",
            )}
          >
            <span
              ref={nameRef}
              dir="auto"
              title={cut ? channel.name : undefined}
              className={cn(
                "min-w-0",
                compact
                  ? "truncate text-sm"
                  : stacked
                    ? "text-xs leading-[1.15] break-words"
                    : "text-sm leading-tight break-words",
                // The mark takes the name's second line.
                !compact && (unplayable ? "line-clamp-1" : "line-clamp-2"),
              )}
            >
              {channel.name}
            </span>
            {!unplayable ? null : compact ? (
              <CircleOff aria-hidden="true" className="size-3.5 shrink-0" />
            ) : (
              <span className="truncate text-[0.6875rem] leading-tight font-medium">
                {unplayableText}
              </span>
            )}
          </span>
        </button>
        {focused && cut ? (
          <span
            aria-hidden="true"
            data-testid="guide-channel-full-name"
            dir="auto"
            className={cn(
              // No wider than the lanes beside the column, on a phone too.
              "bg-popover text-popover-foreground border-border pointer-events-none absolute start-full z-30 ms-1 w-max max-w-[min(20rem,calc(100vw-var(--guide-channel-width)-1.5rem))] rounded-lg border px-2.5 py-1.5 text-sm font-semibold shadow-lg",
              // The first row is under the header: its bubble starts at the row's top, not above it.
              index === 0 ? "top-1" : "top-1/2 -translate-y-1/2",
            )}
          >
            {name}
          </span>
        ) : null}
        <FavoriteToggle
          channel={channel}
          onToggle={() => handlers.toggleFavorite(channel)}
          data-guide-id={favoriteId}
          tabIndex={tabStopId === favoriteId ? 0 : -1}
          onFocus={() => handlers.focus({ channelId: channel.id, kind: "favorite" })}
          className={cn(
            "hover:bg-accent text-muted-foreground rounded-lg",
            stacked ? "absolute end-[2px] top-[4px] size-[30px]" : wide ? "size-9" : "size-7",
          )}
        />
      </div>
      <div className="relative" style={{ width: laneWidth }}>
        {cells.map((cell) => {
          const left = (cell.startMs - guideStartMs) * pxPerMs;
          const width = Math.max(2, (cell.endMs - cell.startMs) * pxPerMs);
          const onNow = cell.startMs <= nowMs && nowMs < cell.endMs;
          return (
            <GuideCellView
              key={cell.key}
              row={row}
              cell={cell}
              left={left}
              width={width}
              inset={inset}
              // Push a partially visible title past the channel rail. Keep
              // overscanned cells intact for keyboard navigation.
              textShift={
                viewportLeft > left && viewportLeft < left + width ? viewportLeft - left : 0
              }
              onNow={onNow}
              past={cell.endMs <= nowMs}
              elapsed={
                onNow
                  ? Math.min(100, ((nowMs - cell.startMs) / (cell.endMs - cell.startMs)) * 100)
                  : 0
              }
              selected={selectedKey === cell.key}
              tabStop={tabStopId === `cell:${cell.key}`}
              summaries={summaries}
              timeZone={timeZone}
              wide={wide}
              compact={compact}
              handlers={handlers}
            />
          );
        })}
      </div>
    </div>
  );
});

/**
 * A row whose block is not read yet: it holds the row's place, so nothing on
 * screen moves when the channel arrives. The lanes beside it say the time is
 * on its way.
 */
export const GuideRowPlaceholder = memo(function GuideRowPlaceholder({
  index,
  top,
  height,
  laneWidth,
  loadingLabel,
}: {
  index: number;
  top: number;
  height: number;
  laneWidth: number;
  loadingLabel: string;
}) {
  return (
    <div
      role="row"
      aria-rowindex={index + 2}
      aria-busy="true"
      data-guide-loading=""
      className="border-border/70 absolute flex border-b"
      style={{
        top: 0,
        left: 0,
        transform: `translateY(${top}px)`,
        height,
        width: fromColumn(laneWidth),
      }}
    >
      <div
        role="rowheader"
        aria-label={loadingLabel}
        className="bg-card border-border sticky z-20 flex shrink-0 items-center gap-2 border-e ps-3 pe-2"
        style={{ left: 0, width: fromColumn() }}
      >
        <span aria-hidden="true" className="bg-muted size-8 shrink-0 rounded-md" />
        <span aria-hidden="true" className="bg-muted h-3 w-2/3 rounded" />
      </div>
    </div>
  );
});
