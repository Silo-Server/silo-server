import {
  memo,
  type CSSProperties,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
} from "react";
import { defaultRangeExtractor, useVirtualizer, type Range } from "@tanstack/react-virtual";
import type { TVChannel } from "@/api/v2/tv";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useAppLanguage, useT } from "@/i18n";
import {
  cellIndexAt,
  cellRangeWithin,
  GUIDE_STEP_MS,
  type GuideCell,
  type GuideRow,
} from "@/lib/tv/guide";
import { GUIDE_BLOCK_ROWS } from "@/lib/tv/guideBlocks";
import { indexSheet, type GuideSheet, type SheetBlock } from "@/lib/tv/guideSheet";
import { formatGuideDay, midnightsWithin } from "@/lib/tv/timeZone";
import { cn } from "@/lib/utils";
import { GuideBands, type GuideBandRows } from "./GuideBands";
import {
  GuideRowPlaceholder,
  GuideRowView,
  type ActiveCell,
  type GuideHover,
  type RowHandlers,
} from "./GuideRow";
import { GUIDE_TAIL_WIDTH, GuideRuler, RULER_HEIGHT } from "./GuideRuler";
import { guideLaneScale, type GuidePosition } from "./guideScale";
import { fromColumn, GUIDE_COLUMN_VAR, useGuideColumnWidth } from "@/lib/tv/guideColumn";
import { bindGuidePan } from "./guidePan";
import { GuideColumnResizer } from "./GuideColumnResizer";
import { UNMEASURED, useGuideViewport } from "./useGuideViewport";
import { guideStepStart, type GuideSpan } from "@/lib/tv/guideTimeline";

/** A row's height: roomy by default, one line of text when compact. */
export const GUIDE_ROW_HEIGHT = 76;
export const GUIDE_COMPACT_ROW_HEIGHT = 44;
// Cells this far outside the viewport are still rendered, so a scroll shows
// programs at once instead of blank lanes.
const OVERSCAN_PX = 480;
const HOUR_MS = 60 * 60 * 1000;
const NO_PARTS: readonly GuideFailedPart[] = [];

const OPENS_AT_NOW: GuidePosition = { ms: null, seq: 0 };

/** A step off the end of the held cells, waiting for the time past it to be read. */
interface PendingStep {
  channelId: string;
  fromKey: string;
  direction: 1 | -1;
}

export interface GuideSelection {
  channelId: string;
  cellKey: string;
}

/** A part of the lanes whose read failed: some rows, over some time. */
export interface GuideFailedPart {
  fromRow: number;
  toRow: number;
  span: GuideSpan;
}

interface GuideGridProps {
  /**
   * What to draw: the list's length and the blocks of it that are read. The
   * grid lays every row out from the length alone and draws a row whose block
   * is not read as a placeholder.
   */
  guide: GuideSheet;
  /** Now on the server's clock; places the now-line. */
  nowMs: number;
  /** The IANA zone times are shown in. */
  timeZone: string;
  selection: GuideSelection | null;
  /** A cell the viewer picked, or moved keyboard focus to. */
  onSelect: (row: GuideRow, cell: GuideCell, source: "pointer" | "keyboard") => void;
  /** The viewer asked for more about a cell (Space). */
  onDetails?: (row: GuideRow, cell: GuideCell) => void;
  onTune: (channel: TVChannel) => void;
  onToggleFavorite: (channel: TVChannel) => void;
  /** A mouse is over a program or a block, or (null) has left it. Keep it stable: every row holds it. */
  onHover?: (over: GuideHover | null) => void;
  /** Brought into view when the grid first shows: the channel tuned last. */
  initialChannelId?: string | null;
  /** Where that channel is in the list, when its row is not read yet. */
  initialRow?: number | null;
  /** Shorter rows with one line of text: more channels on screen. */
  compact?: boolean;
  /** A landscape phone can show two stations by trimming vertical padding. */
  short?: boolean;
  /**
   * The time the lanes span: everything the server keeps, whatever part of it
   * `guide` holds. The lanes are laid out over all of it from the start, so
   * nothing on screen moves when held time is added or dropped, also in the
   * middle of a scroll. Time that is not held is drawn as loading. Without
   * it the lanes span what `guide` holds.
   */
  span?: GuideSpan;
  /** Where to scroll to: when the grid opens, and again for each new request. */
  position?: GuidePosition;
  /** A channel to bring on screen, rows below or above: again for each new `seq`. */
  revealRow?: { channelId: string; index?: number; seq: number } | null;
  /**
   * Where the viewer was when a grid before this one went away (a search
   * that matched nothing took it off the page): a grid that is drawn again
   * opens there, not where it was last sent. Not while following now.
   */
  resumeAt?: { readonly current: GuideSpan | null };
  followsNow?: boolean;
  /** The time the lanes show, told whenever it changes. */
  onView?: (fromMs: number, toMs: number) => void;
  /** The rows on screen, by their place in the list, told whenever they change. */
  onRows?: (from: number, to: number) => void;
  /** Hold background reads while panning or dragging a native scrollbar. */
  onScrollDrag?: (dragging: boolean) => void;
  /**
   * Which list the rows are of, and the row it opens at: when another list
   * is shown in the same grid (a filter, a search, back from a search), the
   * grid goes to that row, the first of a new list or where the viewer was.
   */
  list?: { key: string; row: number };
  /** A row to bring to the top, again for each new `seq`: the channel the viewer looked at moved. */
  scrollToRow?: { index: number; seq: number } | null;
  /** Parts whose read failed: said so where they are, with a way to ask again. */
  failed?: readonly GuideFailedPart[];
  onRetry?: () => void;
  /** True while more of the guide is being read. */
  busy?: boolean;
  className?: string;
}

function activeId(active: ActiveCell): string {
  return active.kind === "cell" ? `cell:${active.cellKey}` : `${active.kind}:${active.channelId}`;
}

/** The instant inside a cell that vertical moves keep to: now, when the cell holds it. */
function anchorWithin(cell: GuideCell, nowMs: number): number {
  return Math.max(cell.startMs, Math.min(nowMs, cell.endMs - 1));
}

/**
 * The guide: channels down, time across. Rows are virtualized, and so are the
 * cells of each row, since one channel can hold hundreds of them.
 *
 * It is one tab stop: the cell that holds a `data-guide-id` and tab index 0.
 * The handle that resizes the channel column stands beside the grid in its
 * frame, and is the stop after it. Arrow keys move through channels and programs, Enter
 * watches the focused row's channel and Space shows the focused program's
 * details. The timeline reads left to right in every language, like the
 * player's.
 */
export const GuideGrid = memo(function GuideGrid({
  guide,
  nowMs,
  timeZone,
  selection,
  onSelect,
  onDetails,
  onTune,
  onToggleFavorite,
  onHover,
  initialChannelId,
  initialRow = null,
  compact = false,
  short = false,
  span,
  position = OPENS_AT_NOW,
  revealRow,
  resumeAt,
  followsNow = true,
  onView,
  onRows,
  onScrollDrag,
  list,
  scrollToRow,
  failed = NO_PARTS,
  onRetry,
  busy = false,
  className,
}: GuideGridProps) {
  const t = useT();
  // Times come from a plain helper; follow language and clock-format changes.
  useAppLanguage();
  const wide = useMediaQuery("(min-width: 640px)", true);
  const scale = guideLaneScale(wide, compact);
  const { pxPerMs, nowLeadMs } = scale;
  const channelWidth = useGuideColumnWidth(wide, scale.channelWidth);
  // Where the lanes start and end; each block holds a part of it.
  const originMs = span?.fromMs ?? guide.startMs;
  const lastMs = span?.toMs ?? guide.endMs;
  const laneWidth = (lastMs - originMs) * pxPerMs;
  const rowHeight = compact ? GUIDE_COMPACT_ROW_HEIGHT : short && wide ? 60 : GUIDE_ROW_HEIGHT;
  // How far in from the channel column the now-line sits when the grid opens.
  const nowLead = nowLeadMs * pxPerMs;

  const scrollRef = useRef<HTMLDivElement>(null);
  // The viewport, as the instant at its left edge and its width.
  const { view, readViewRef } = useGuideViewport(scrollRef, originMs, pxPerMs);
  // A step right off the last held cell, or left off the first.
  const pendingStepRef = useRef<PendingStep | null>(null);
  // A step up or down onto a row whose block is not read yet is taken once it is.
  const pendingRowRef = useRef<{
    index: number;
    ms: number;
    kind: ActiveCell["kind"];
  } | null>(null);
  // Handlers that live as long as the grid read the latest props here.
  const latest = useRef({
    onSelect,
    onTune,
    onToggleFavorite,
    onView,
    onRows,
    onScrollDrag,
    nowMs,
  });
  useLayoutEffect(() => {
    latest.current = { onSelect, onTune, onToggleFavorite, onView, onRows, onScrollDrag, nowMs };
  });
  const [active, setActive] = useState<ActiveCell | null>(null);
  // The instant vertical moves keep to, so Down then Up returns to the same program.
  const focusMsRef = useRef<number | null>(null);
  // Set when a key moved the active cell: the next render takes DOM focus to it.
  const focusPendingRef = useRef(false);
  // Whether focus was last seen inside the grid. A cell that is removed takes
  // focus with it without a word; moving focus elsewhere says so.
  const focusWithinRef = useRef(false);

  // The rows read, found by place and by channel. A row of the list whose
  // block is not read has no channel yet: it is drawn as a placeholder.
  const sheet = useMemo(() => indexSheet(guide), [guide]);
  const total = guide.total;
  const rowAt = sheet.rowAt;
  const indexOf = sheet.indexOf;
  // The time held for a row: its block's.
  const heldOf = useCallback(
    (index: number): SheetBlock | undefined => sheet.blockAt(index),
    [sheet],
  );
  // The rows on screen as last told: where a tab stop is found when focus has
  // nowhere else to go. Kept in a ref during normal scrolling so moving row by
  // row does not trigger a second grid render unless the tab stop falls back to it.
  const rowsOnScreenRef = useRef<{ from: number; to: number } | null>(null);
  const [rowsOnScreen, setRowsOnScreen] = useState<{ from: number; to: number } | null>(null);
  const holdsCandidate = useCallback(
    (candidate: ActiveCell | null): candidate is ActiveCell => {
      if (!candidate) return false;
      const index = indexOf(candidate.channelId);
      if (index === undefined) return false;
      return (
        candidate.kind !== "cell" ||
        rowAt(index)!.cells.some((cell) => cell.key === candidate.cellKey)
      );
    },
    [indexOf, rowAt],
  );
  const selectedCandidate = useMemo<ActiveCell | null>(
    () =>
      selection
        ? { channelId: selection.channelId, kind: "cell", cellKey: selection.cellKey }
        : null,
    [selection],
  );
  const needsFallbackTabStop = !holdsCandidate(active) && !holdsCandidate(selectedCandidate);
  // The grid's one tab stop: where focus is, else the selected cell, else the
  // first channel read. A cell that a new window no longer holds cannot be it.
  const tabStop = useMemo<ActiveCell | null>(() => {
    if (holdsCandidate(active)) return active;
    if (holdsCandidate(selectedCandidate)) return selectedCandidate;
    // The first row read among those on screen; else the first read at all.
    let first = sheet.rows[0];
    const shown = rowsOnScreenRef.current ?? rowsOnScreen;
    if (shown) {
      for (const block of guide.blocks) {
        const at = Math.max(shown.from, block.offset);
        if (at <= shown.to && at < block.offset + block.rows.length) {
          first = block.rows[at - block.offset];
          break;
        }
      }
    }
    return first ? { channelId: first.channel.id, kind: "channel" } : null;
  }, [active, guide.blocks, holdsCandidate, rowsOnScreen, selectedCandidate, sheet]);
  const tabStopId = tabStop ? activeId(tabStop) : null;
  const tabStopRowIndex = tabStop ? (indexOf(tabStop.channelId) ?? -1) : -1;

  const virtualizer = useVirtualizer({
    count: total,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => rowHeight,
    overscan: 4,
    // Avoid synchronous ReactDOM.flushSync inside scroll events so fast drags
    // and wheel scrolls keep frame pacing smooth across 15,000+ channels.
    useFlushSync: false,
    // Include the ruler in row coordinates as well as reserving its sticky
    // height when scrolling. Otherwise a reveal can stop one ruler too soon.
    paddingStart: RULER_HEIGHT,
    scrollPaddingStart: RULER_HEIGHT,
    // The row holding the tab stop stays mounted while it is scrolled away,
    // before the grid was ever focused too, so Tab always finds a way in.
    rangeExtractor: useCallback(
      (range: Range) => {
        const indexes = defaultRangeExtractor(range);
        if (tabStopRowIndex >= 0 && !indexes.includes(tabStopRowIndex)) {
          indexes.push(tabStopRowIndex);
          indexes.sort((a, b) => a - b);
        }
        return indexes;
      },
      [tabStopRowIndex],
    ),
  });
  // Rows are all one height; a change of it places every row again.
  useEffect(() => {
    virtualizer.measure?.();
  }, [rowHeight, virtualizer]);

  // Whether any channel read has a number: then every row keeps the number's place.
  const numbered = useMemo(() => sheet.rows.some((row) => row.channel.number), [sheet]);
  const nowInWindow = nowMs >= originMs && nowMs < lastMs;
  const nowLeft = (nowMs - originMs) * pxPerMs;

  // The grid opens with the now-line a little in from the channel column and
  // the channel tuned last in view. After that it scrolls only where it is
  // asked to.
  const positionedRef = useRef<{ seq: number; pxPerMs: number; channelWidth: number } | null>(null);
  const openingRowRef = useRef<number | null>(null);
  // The row a moved channel is at, until the grid shows it.
  const movingToRef = useRef<number | null>(null);
  useLayoutEffect(() => {
    const element = scrollRef.current;
    const before = positionedRef.current;
    if (!element) return;
    const rescaled = before?.seq === position.seq;
    if (rescaled && before.pxPerMs === pxPerMs) return;
    positionedRef.current = { seq: position.seq, pxPerMs, channelWidth };

    // A rotated phone changes how many pixels represent a minute. An old
    // scrollLeft can then put us hours away from the program on screen.
    const resume = before === null && !followsNow ? resumeAt?.current : null;
    let left = resume
      ? (resume.fromMs - originMs) * pxPerMs
      : position.ms === null
        ? nowLeft - nowLead
        : (position.ms - originMs) * pxPerMs;
    if (rescaled) {
      if (!followsNow) left = (view.startMs - originMs) * pxPerMs;
      // A future selection can fit on the wide screen but fall beyond the
      // narrower one. Only bring it along if it was actually in view.
      const row = selection && indexOf(selection.channelId);
      const picked =
        row == null ? null : rowAt(row)?.cells.find((cell) => cell.key === selection?.cellKey);
      const oldEnd = view.startMs + (view.width - before.channelWidth) / before.pxPerMs;
      const room = element.clientWidth - channelWidth;
      if (picked && room > 0 && picked.startMs < oldEnd && picked.endMs > view.startMs) {
        const start = (picked.startMs - originMs) * pxPerMs;
        const end = (picked.endMs - originMs) * pxPerMs;
        if (start >= left + room || end <= left) left = start;
      }
    } else if (before && !element.contains(document.activeElement)) {
      // A time jump from outside the grid gives Tab to the new selection.
      setActive(null);
    }
    element.scrollLeft = Math.max(0, left);
    readViewRef.current();
    if (before === null && (initialChannelId || initialRow !== null)) {
      const index =
        (initialChannelId ? indexOf(initialChannelId) : undefined) ?? initialRow ?? undefined;
      // Only a channel below the first screenful: one already in view stays
      // where it is, and the lineup opens at its top.
      const inView =
        index !== undefined && (index + 1) * rowHeight <= element.clientHeight - RULER_HEIGHT;
      if (index !== undefined && index < total && !inView) {
        // Until it is on screen, the rows above it are not what the grid shows.
        openingRowRef.current = index;
        // In a short dock, centering leaves two partial rows around the
        // tuned station. Align below the ruler to show the next station too.
        virtualizer.scrollToIndex(index, {
          align: element.clientHeight < rowHeight * 3 + RULER_HEIGHT ? "start" : "center",
        });
      }
    }
  }, [
    followsNow,
    channelWidth,
    selection,
    rowAt,
    view,
    initialChannelId,
    readViewRef,
    nowLead,
    nowLeft,
    originMs,
    position,
    pxPerMs,
    resumeAt,
    rowHeight,
    indexOf,
    initialRow,
    total,
    virtualizer,
  ]);

  // Rotation, larger type and the filter bar change how many stations fit.
  // Keep a visible selection on screen without undoing a deliberate scroll
  // away from it. Row positions include the sticky ruler.
  const selectedRow = selection ? indexOf(selection.channelId) : undefined;
  const previousSize = useRef<{ row: number; height: number } | null>(null);
  const [viewportHeight, setViewportHeight] = useState(0);
  useLayoutEffect(() => {
    const grid = scrollRef.current;
    if (!grid) return;
    const fit = () => {
      const height = grid.clientHeight;
      setViewportHeight((current) => (current === height ? current : height));
      const was = previousSize.current;
      previousSize.current = { row: rowHeight, height };
      if (!was || selectedRow === undefined || (was.row === rowHeight && was.height === height))
        return;
      const top = grid.scrollTop;
      const inView = (row: number, room: number) =>
        selectedRow * row >= top - 1 && (selectedRow + 1) * row <= top + room - RULER_HEIGHT + 1;
      if (inView(was.row, was.height) && !inView(rowHeight, height)) {
        grid.scrollTop = selectedRow * rowHeight;
      }
    };
    fit();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(fit);
    observer.observe(grid);
    return () => observer.disconnect();
  }, [rowHeight, selectedRow]);

  // What held focus is gone (its channel left the lineup, a new window no
  // longer holds its program, or the schedule changed under it): the tab stop
  // falls back. If focus was on it and has gone nowhere else, it moves to the
  // tab stop, which is the selected cell when there is one: the viewer stays
  // in the grid instead of being dropped at the top of the page.
  //
  // A cell whose time is merely not held any more (the viewer scrolled far
  // from it) is different: it is still where focus belongs. Nothing else
  // takes it, and when its time is held again focus goes back to it, so the
  // arrow keys go on from the cell the viewer left.
  const activeSpanRef = useRef<{ id: string; startMs: number; endMs: number } | null>(null);
  const refocusRef = useRef<string | null>(null);
  useEffect(() => {
    if (!active) return;
    const focusFellOff =
      focusWithinRef.current &&
      (document.activeElement === null || document.activeElement === document.body);
    if (tabStop === active) {
      if (active.kind === "cell") {
        const at = indexOf(active.channelId);
        const row = at === undefined ? undefined : rowAt(at);
        const cell = row?.cells.find((candidate) => candidate.key === active.cellKey);
        if (cell) {
          activeSpanRef.current = {
            id: activeId(active),
            startMs: cell.startMs,
            endMs: cell.endMs,
          };
        }
      }
      // Back from time that was not held: focus returns to it, unless the
      // viewer has put focus somewhere else meanwhile.
      if (refocusRef.current === activeId(active)) {
        refocusRef.current = null;
        if (focusFellOff) {
          scrollRef.current
            ?.querySelector<HTMLElement>(`[data-guide-id="${CSS.escape(activeId(active))}"]`)
            ?.focus({ preventScroll: true });
        }
      }
      return;
    }
    const span = activeSpanRef.current;
    // Its row's time, or none when its row's block is not read at all.
    const at = indexOf(active.channelId);
    const held = at === undefined ? undefined : heldOf(at);
    // Its row is drawn and only its time is not held: focus waits for it.
    // A row not drawn at all (its block is far from the screen, or not read)
    // gives focus up to a row on screen.
    const notHeld =
      span !== null &&
      span.id === activeId(active) &&
      held !== undefined &&
      (span.endMs <= held.startMs || span.startMs >= held.endMs);
    if (notHeld) {
      if (focusFellOff) refocusRef.current = span.id;
      return;
    }
    if (focusFellOff && tabStop) {
      focusPendingRef.current = true;
      setActive(tabStop);
    } else {
      // With no row on screen read yet, focus goes to the first that is.
      if (focusFellOff) focusWhenReadRef.current = true;
      setActive(null);
    }
  }, [active, heldOf, indexOf, rowAt, tabStop]);
  const focusWhenReadRef = useRef(false);
  useEffect(() => {
    if (!focusWhenReadRef.current || !tabStop) return;
    focusWhenReadRef.current = false;
    if (document.activeElement !== null && document.activeElement !== document.body) return;
    focusPendingRef.current = true;
    setActive(tabStop);
  }, [tabStop]);

  const visibleFromMs = view.startMs - OVERSCAN_PX / pxPerMs;
  const visibleToMs = view.startMs + (view.width + OVERSCAN_PX) / pxPerMs;
  // The hours on screen and a little around them: labels and day marks are
  // drawn for these.
  const nearFromMs = Math.floor(visibleFromMs / HOUR_MS) * HOUR_MS;
  const nearToMs = Math.ceil(visibleToMs / HOUR_MS) * HOUR_MS;
  const viewLeftPx = (view.startMs - originMs) * pxPerMs;

  // The time the lanes show, for whoever reads the guide around it.
  const lanesToMs = view.startMs + Math.max(0, view.width - channelWidth) / pxPerMs;
  useEffect(() => {
    if (view !== UNMEASURED) latest.current.onView?.(view.startMs, lanesToMs);
  }, [lanesToMs, view]);
  // The rows on screen, for whoever reads the blocks that hold them.
  const virtualRows = virtualizer.getVirtualItems();
  const firstRendered = virtualRows[0]?.index ?? 0;
  const lastRendered = virtualRows.at(-1)?.index ?? 0;
  const shownRows = virtualizer.range ?? { startIndex: firstRendered, endIndex: lastRendered };
  useLayoutEffect(() => {
    const opening = openingRowRef.current;
    if (opening !== null) {
      // The grid is on its way to the row it opens at: rows it passed are not asked for.
      if (opening < shownRows.startIndex || opening > shownRows.endIndex) return;
      openingRowRef.current = null;
    }
    const moving = movingToRef.current;
    if (moving !== null) {
      // Nor the rows it shows while a moved channel's row is not in the list yet.
      if (moving < shownRows.startIndex || moving > shownRows.endIndex) return;
      movingToRef.current = null;
    }
    if (total > 0) latest.current.onRows?.(shownRows.startIndex, shownRows.endIndex);
    rowsOnScreenRef.current = { from: shownRows.startIndex, to: shownRows.endIndex };
    if (needsFallbackTabStop) {
      const tabInShown =
        tabStopRowIndex >= shownRows.startIndex && tabStopRowIndex <= shownRows.endIndex;
      if (!tabInShown) {
        let hasLoadedInShown = false;
        for (const block of guide.blocks) {
          const at = Math.max(shownRows.startIndex, block.offset);
          if (at <= shownRows.endIndex && at < block.offset + block.rows.length) {
            hasLoadedInShown = true;
            break;
          }
        }
        if (hasLoadedInShown) {
          setRowsOnScreen((current) =>
            current?.from === shownRows.startIndex && current.to === shownRows.endIndex
              ? current
              : { from: shownRows.startIndex, to: shownRows.endIndex },
          );
        }
      }
    }
  }, [
    guide.blocks,
    needsFallbackTabStop,
    onRows,
    shownRows.endIndex,
    shownRows.startIndex,
    tabStopRowIndex,
    total,
  ]);

  useEffect(() => {
    const element = scrollRef.current;
    if (!element) return;
    return bindGuidePan(
      element,
      () => {
        openingRowRef.current = null;
        movingToRef.current = null;
      },
      (dragging) => {
        if (dragging) {
          pendingRowRef.current = null;
          pendingStepRef.current = null;
        }
        latest.current.onScrollDrag?.(dragging);
      },
    );
  }, []);

  // Another list in the same grid opens at its own row, not where the last one was scrolled.
  const listKeyRef = useRef(list?.key);
  useLayoutEffect(() => {
    if (!list || listKeyRef.current === list.key) return;
    listKeyRef.current = list.key;
    // A step waiting for a row of the last list is not taken in this one.
    pendingStepRef.current = null;
    pendingRowRef.current = null;
    const element = scrollRef.current;
    if (list.row <= 0 && element) element.scrollTop = 0;
    else virtualizer.scrollToIndex(list.row, { align: "start" });
  }, [list, virtualizer]);
  // The channel the viewer looked at moved in a changed lineup: the grid
  // follows it. A row past the end of the rows drawn (the lineup grew, and
  // its rows are on their way) is gone to once the list holds it.
  const movedRef = useRef(scrollToRow?.seq ?? 0);
  useLayoutEffect(() => {
    if (!scrollToRow || scrollToRow.seq === movedRef.current) return;
    movingToRef.current = scrollToRow.index;
    if (scrollToRow.index >= total) return;
    movedRef.current = scrollToRow.seq;
    virtualizer.scrollToIndex(scrollToRow.index, { align: "start" });
  }, [scrollToRow, total, virtualizer]);

  const revealedRef = useRef(revealRow?.seq ?? 0);
  useEffect(() => {
    if (!revealRow || revealRow.seq === revealedRef.current) return;
    const index = indexOf(revealRow.channelId) ?? revealRow.index;
    // Not among the rows read yet, and its place not known: brought on screen when it is.
    if (index === undefined) return;
    revealedRef.current = revealRow.seq;
    virtualizer.scrollToIndex(index, { align: "auto" });
  }, [revealRow, indexOf, virtualizer]);

  const reveal = useCallback(
    (next: ActiveCell) => {
      const element = scrollRef.current;
      const rowIndex = indexOf(next.channelId);
      if (!element || rowIndex === undefined) return;
      virtualizer.scrollToIndex(rowIndex, { align: "auto" });
      if (next.kind !== "cell") return;
      const cell = rowAt(rowIndex)?.cells.find((candidate) => candidate.key === next.cellKey);
      if (!cell) return;
      const left = (cell.startMs - originMs) * pxPerMs;
      const right = (cell.endMs - originMs) * pxPerMs;
      const viewLeft = element.scrollLeft;
      const viewWidth = Math.max(0, element.clientWidth - channelWidth);
      if (left < viewLeft) element.scrollLeft = Math.max(0, left - 16);
      else if (left > viewLeft + viewWidth - 80 || right > viewLeft + viewWidth)
        element.scrollLeft = Math.min(left - 16, Math.max(0, right - viewWidth + 16));
    },
    [channelWidth, originMs, pxPerMs, indexOf, rowAt, virtualizer],
  );

  const moveTo = useCallback(
    (next: ActiveCell) => {
      focusPendingRef.current = true;
      setActive(next);
      reveal(next);
    },
    [reveal],
  );

  // Focus follows the active cell once its element is mounted.
  useLayoutEffect(() => {
    if (!focusPendingRef.current || !active) return;
    const element = scrollRef.current?.querySelector<HTMLElement>(
      `[data-guide-id="${CSS.escape(activeId(active))}"]`,
    );
    if (!element) return;
    focusPendingRef.current = false;
    element.focus({ preventScroll: true });
  });

  // A step off the held cells is taken once the time past them is read: the
  // cell after the one it left, which the read may also have made longer.
  useLayoutEffect(() => {
    const pending = pendingStepRef.current;
    if (!pending) return;
    const at = indexOf(pending.channelId);
    const row = at === undefined ? undefined : rowAt(at);
    const index = row ? row.cells.findIndex((cell) => cell.key === pending.fromKey) : -1;
    if (!row || index < 0) {
      pendingStepRef.current = null;
      return;
    }
    const cell = row.cells[index + pending.direction];
    if (!cell) return;
    pendingStepRef.current = null;
    focusMsRef.current = anchorWithin(cell, latest.current.nowMs);
    moveTo({ channelId: row.channel.id, kind: "cell", cellKey: cell.key });
    latest.current.onSelect(row, cell, "keyboard");
  }, [moveTo, indexOf, rowAt]);

  // A vertical move keeps Watch and Details on the focused channel, even
  // when focus is on its name or favorite button instead of the program.
  const moveToRow = useCallback(
    (row: GuideRow, ms: number, kind: ActiveCell["kind"]) => {
      const cell = row.cells[cellIndexAt(row.cells, ms)];
      const channelId = row.channel.id;
      moveTo(
        kind === "cell" && cell
          ? { channelId, kind, cellKey: cell.key }
          : { channelId, kind: kind === "cell" ? "channel" : kind },
      );
      if (cell) latest.current.onSelect(row, cell, "keyboard");
    },
    [moveTo],
  );

  useLayoutEffect(() => {
    const pending = pendingRowRef.current;
    if (!pending) return;
    const row = rowAt(pending.index);
    if (!row) return;
    // Read, but still at another time: the step waits for its time too.
    const held = heldOf(pending.index);
    if (!held || pending.ms < held.startMs || pending.ms >= held.endMs) return;
    pendingRowRef.current = null;
    moveToRow(row, pending.ms, pending.kind);
  }, [heldOf, moveToRow, rowAt]);

  /**
   * Waits for the time past the row's last or first held cell, and brings the
   * edge of what is held into view, which is what asks for the time past it.
   */
  const stepOff = (row: GuideRow, from: GuideCell, direction: 1 | -1, held: SheetBlock) => {
    pendingStepRef.current = { channelId: row.channel.id, fromKey: from.key, direction };
    const element = scrollRef.current;
    if (!element) return;
    const lanes = Math.max(0, element.clientWidth - channelWidth);
    element.scrollLeft = Math.max(
      0,
      direction === 1
        ? (held.endMs - originMs) * pxPerMs - lanes + 120
        : (held.startMs - originMs) * pxPerMs - 120,
    );
  };

  const handleKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
    const target = (event.target as HTMLElement).closest<HTMLElement>("[data-guide-id]");
    if (!target || !active) return;
    const priorPendingRow = pendingRowRef.current;
    pendingStepRef.current = null;
    pendingRowRef.current = null;
    const rowIndex = indexOf(active.channelId);
    if (rowIndex === undefined) return;
    const row = rowAt(rowIndex)!;
    const held = heldOf(rowIndex);
    // The schedule goes on before or after what is held for this row.
    const moreBefore = held !== undefined && held.startMs > originMs;
    const moreAfter = held !== undefined && held.endMs < lastMs;
    const cellIndex =
      active.kind === "cell" ? row.cells.findIndex((cell) => cell.key === active.cellKey) : -1;
    const cellAt = (candidate: GuideRow, ms: number): ActiveCell | null => {
      const index = cellIndexAt(candidate.cells, ms);
      const cell = candidate.cells[index];
      return cell ? { channelId: candidate.channel.id, kind: "cell", cellKey: cell.key } : null;
    };
    const anchorMs = () => {
      if (focusMsRef.current !== null) return focusMsRef.current;
      const cell = row.cells[cellIndex];
      return cell ? anchorWithin(cell, nowMs) : nowMs;
    };

    // The end marker can fill a phone's entire lane. No block covers an
    // instant beyond the schedule, so stay inside its final program there.
    const stationMs =
      nowMs >= view.startMs && nowMs < lanesToMs
        ? nowMs
        : Math.max(originMs, Math.min(view.startMs, lastMs - 1));
    let next: ActiveCell | null = null;
    switch (event.key) {
      case "ArrowRight": {
        if (active.kind === "channel") {
          next = { channelId: row.channel.id, kind: "favorite" };
        } else if (active.kind === "favorite") {
          // Into the lane where the viewer is looking, not at the window's start.
          next = cellAt(row, stationMs);
        } else {
          const cell = row.cells[cellIndex + 1];
          if (cell) next = { channelId: row.channel.id, kind: "cell", cellKey: cell.key };
          else if (moreAfter && row.cells[cellIndex]) {
            // The schedule goes on past what is held: the step waits for it.
            event.preventDefault();
            stepOff(row, row.cells[cellIndex]!, 1, held!);
            return;
          }
        }
        if (next?.kind === "cell") {
          const key = next.cellKey;
          const cell = row.cells.find((candidate) => candidate.key === key);
          if (cell) focusMsRef.current = anchorWithin(cell, nowMs);
        }
        break;
      }
      case "ArrowLeft": {
        if (active.kind === "cell") {
          const cell = row.cells[cellIndex - 1];
          if (cell) {
            next = { channelId: row.channel.id, kind: "cell", cellKey: cell.key };
            focusMsRef.current = anchorWithin(cell, nowMs);
          } else if (moreBefore && row.cells[cellIndex]) {
            // Earlier time is kept and not held yet: the step waits for it.
            event.preventDefault();
            stepOff(row, row.cells[cellIndex]!, -1, held!);
            return;
          } else {
            next = { channelId: row.channel.id, kind: "favorite" };
          }
        } else if (active.kind === "favorite") {
          next = { channelId: row.channel.id, kind: "channel" };
        }
        break;
      }
      case "ArrowUp":
      case "ArrowDown":
      case "PageUp":
      case "PageDown": {
        const down = event.key === "ArrowDown" || event.key === "PageDown";
        const distance =
          event.key === "PageUp" || event.key === "PageDown"
            ? Math.max(1, Math.floor((event.currentTarget.clientHeight - RULER_HEIGHT) / rowHeight))
            : 1;
        const baseIndex = priorPendingRow?.index ?? rowIndex;
        const otherIndex = Math.min(
          total - 1,
          Math.max(0, baseIndex + (down ? distance : -distance)),
        );
        if (otherIndex === baseIndex && !priorPendingRow) break;
        event.preventDefault();
        const other = rowAt(otherIndex);
        const ms = priorPendingRow?.ms ?? (active.kind === "cell" ? anchorMs() : stationMs);
        if (active.kind === "cell") focusMsRef.current = ms;
        const otherHeld = heldOf(otherIndex);
        if (other && otherHeld && ms >= otherHeld.startMs && ms < otherHeld.endMs) {
          moveToRow(other, ms, active.kind);
          return;
        }
        // Bring the row and its time into view to request the missing block.
        pendingRowRef.current = { index: otherIndex, ms, kind: active.kind };
        virtualizer.scrollToIndex(otherIndex, { align: "auto" });
        const element = event.currentTarget;
        const x = (ms - originMs) * pxPerMs;
        const lanes = Math.max(0, element.clientWidth - channelWidth);
        if (x < element.scrollLeft || x >= element.scrollLeft + lanes) {
          element.scrollLeft = Math.max(0, x - lanes / 2);
        }
        return;
      }
      case "Home": {
        // The row's first cell is its channel: the timeline has no first
        // program to go to, and Left would walk two days back to reach this.
        if (active.kind !== "channel") next = { channelId: row.channel.id, kind: "channel" };
        break;
      }
      case "End": {
        // The last cell on screen in the row: the schedule's own end is two
        // weeks away, and the last cell held is wherever reading stopped.
        const cell = row.cells[cellIndexAt(row.cells, lanesToMs - 1)];
        if (cell && active.kind === "cell") {
          next = { channelId: row.channel.id, kind: "cell", cellKey: cell.key };
          focusMsRef.current = cell.startMs;
        }
        break;
      }
      case "Enter": {
        event.preventDefault();
        if (active.kind === "favorite") onToggleFavorite(row.channel);
        else onTune(row.channel);
        return;
      }
      case " ": {
        event.preventDefault();
        if (active.kind === "favorite") {
          onToggleFavorite(row.channel);
        } else {
          const cell =
            active.kind === "cell"
              ? row.cells[cellIndex]
              : row.cells[cellIndexAt(row.cells, stationMs)];
          if (cell) {
            onSelect(row, cell, "pointer");
            onDetails?.(row, cell);
          }
        }
        return;
      }
      default:
        return;
    }
    // With nowhere to go the key keeps its own meaning: the page scrolls.
    if (!next) return;
    event.preventDefault();
    moveTo(next);
    if (next.kind === "cell") {
      const nextRow = rowAt(indexOf(next.channelId)!)!;
      const cell = nextRow.cells.find((candidate) => candidate.key === next.cellKey);
      if (cell) onSelect(nextRow, cell, "keyboard");
    }
  };

  // The rows keep one set of handlers for their whole life, so a row redraws
  // only when something it shows changed.
  const handlers = useMemo<RowHandlers>(
    () => ({
      focus: setActive,
      pick: (row, cell) => {
        // A click replaces a step still waiting for its row or its time.
        pendingStepRef.current = null;
        pendingRowRef.current = null;
        focusMsRef.current = anchorWithin(cell, latest.current.nowMs);
        latest.current.onSelect(row, cell, "pointer");
      },
      tune: (channel) => latest.current.onTune(channel),
      toggleFavorite: (channel) => latest.current.onToggleFavorite(channel),
      hover: onHover,
    }),
    [onHover],
  );

  // What the lanes say about the rows drawn: time on its way, or failed. Rows
  // of one block share their time, so the rows drawn are a few runs. Only the
  // rows drawn: the tab stop's row can be drawn thousands of rows away, and
  // the rows between are not, nor are their bands.
  const drawnRows = virtualRows.map((row) => row.index).join(",");
  const bandRows = useMemo<GuideBandRows[]>(() => {
    const runs: GuideBandRows[] = [];
    const indexes = total > 0 && drawnRows !== "" ? drawnRows.split(",").map(Number) : [];
    for (const index of indexes) {
      const block = heldOf(index);
      const last = runs.at(-1);
      // Rows not read are split by the block that will hold them: each has
      // its own read, which can fail alone.
      const sameUnread =
        block === undefined &&
        last !== undefined &&
        Math.floor(last.fromRow / GUIDE_BLOCK_ROWS) === Math.floor(index / GUIDE_BLOCK_ROWS);
      if (last && last.block === block && last.toRow === index && (block || sameUnread)) {
        last.toRow = index + 1;
        continue;
      }
      runs.push({
        block,
        fromRow: index,
        toRow: index + 1,
        top: 0,
        height: 0,
        held: null,
        failed: [],
      });
    }
    for (const run of runs) {
      run.top = RULER_HEIGHT + run.fromRow * rowHeight;
      run.height = (run.toRow - run.fromRow) * rowHeight;
      run.held = run.block ? { fromMs: run.block.startMs, toMs: run.block.endMs } : null;
      run.failed = failed
        .filter((part) => part.fromRow < run.toRow && part.toRow > run.fromRow)
        .map((part) => part.span);
    }
    return runs;
  }, [drawnRows, failed, heldOf, rowHeight, total]);

  const totalHeight = virtualizer.getTotalSize();
  // Size vertical overlays (now-line, schedule start/end, day dividers) to the
  // viewport height inside a single sticky wrapper so they never span >1M px
  // and never mutate inline styles during vertical scroll.
  const rowsTotalHeight = Math.max(0, totalHeight - RULER_HEIGHT);
  const overlayHeight =
    viewportHeight > RULER_HEIGHT
      ? Math.min(rowsTotalHeight, viewportHeight - RULER_HEIGHT)
      : rowsTotalHeight;
  const loadingLabel = t("web.tv.guide.loading");
  // The day most of what is on screen is on, and each midnight in the held
  // time: the ruler shows clock times only, and the view can be days from today.
  const windowDay = formatGuideDay(
    view === UNMEASURED
      ? guide.startMs
      : Math.min(Math.max((view.startMs + lanesToMs) / 2, originMs), lastMs - 1),
    timeZone,
  );
  const midnights = useMemo(
    // Near the screen only: the schedule is sixteen days long.
    () => midnightsWithin(Math.max(originMs, nearFromMs), Math.min(lastMs, nearToMs), timeZone),
    [lastMs, nearFromMs, nearToMs, originMs, timeZone],
  );

  return (
    // The frame: the grid, and beside it the handle that resizes its channel
    // column. Physical on purpose: time runs left to right in every language.
    <div
      dir="ltr"
      className={cn("relative flex flex-col", className)}
      style={{ [GUIDE_COLUMN_VAR]: `${channelWidth}px` } as CSSProperties}
    >
      <div
        ref={scrollRef}
        role="grid"
        aria-label={t("web.tv.guide.gridLabel", { day: windowDay })}
        aria-rowcount={total + 1}
        aria-busy={busy}
        data-now-lead={channelWidth + nowLead}
        data-compact={compact ? "true" : undefined}
        data-numbered={numbered ? "" : undefined}
        onKeyDown={handleKeyDown}
        onFocus={() => {
          focusWithinRef.current = true;
        }}
        onBlur={(event) => {
          const to = event.relatedTarget;
          // Focus went elsewhere on the page: a step still waiting is not taken.
          if (to instanceof Node && !event.currentTarget.contains(to)) {
            focusWithinRef.current = false;
            pendingStepRef.current = null;
            pendingRowRef.current = null;
          }
        }}
        onDragStart={(event) => event.preventDefault()}
        className="tv-guide-scroll group/lineup border-border bg-card relative min-h-0 flex-1 cursor-grab overflow-auto overscroll-contain rounded-2xl border select-none"
      >
        <div
          className="relative"
          style={{ width: fromColumn(laneWidth + GUIDE_TAIL_WIDTH), height: totalHeight }}
        >
          {/* Vertical overlays pinned vertically to the viewport under the ruler.
            Drawn first in DOM order so every row and cell sits over them without
            spanning >1M px or mutating styles while scrolling. */}
          <div
            aria-hidden="true"
            className="pointer-events-none sticky z-0"
            style={{ top: RULER_HEIGHT, height: 0, width: "100%" }}
          >
            {/* Now-line. */}
            {nowInWindow && (
              <div
                aria-hidden="true"
                data-testid="guide-now-line"
                className="bg-destructive-fill pointer-events-none absolute w-0.5"
                style={{ left: fromColumn(nowLeft), top: 0, height: overlayHeight }}
              />
            )}
            {/* Where the schedule starts: nothing is kept before it. */}
            <div
              aria-hidden="true"
              className="border-muted-foreground/70 pointer-events-none absolute border-s-2"
              style={{ left: fromColumn(), top: 0, height: overlayHeight }}
            />
            {/* Where it ends: nothing is scheduled past it. */}
            <div
              aria-hidden="true"
              data-testid="guide-tail"
              className="border-muted-foreground/70 pointer-events-none absolute border-s-2 bg-[repeating-linear-gradient(135deg,transparent_0_7px,var(--border)_7px_8px)]"
              style={{
                left: fromColumn(laneWidth),
                width: GUIDE_TAIL_WIDTH,
                top: 0,
                height: overlayHeight,
              }}
            />
            {/* Where a new day starts, down the lanes */}
            {midnights.map((ms) => (
              <div
                key={ms}
                aria-hidden="true"
                className="border-primary/40 pointer-events-none absolute border-s border-dashed"
                style={{
                  left: fromColumn((ms - originMs) * pxPerMs),
                  top: 0,
                  height: overlayHeight,
                }}
              />
            ))}
          </div>

          <GuideRuler
            startMs={originMs}
            endMs={lastMs}
            fromMs={nearFromMs}
            toMs={nearToMs}
            viewportLeft={viewLeftPx}
            viewportRight={viewLeftPx + Math.max(0, view.width - channelWidth)}
            shownFromMs={guideStepStart(view.startMs)}
            shownToMs={guideStepStart(lanesToMs) + GUIDE_STEP_MS}
            nowMs={nowMs}
            timeZone={timeZone}
            pxPerMs={pxPerMs}
            channelCount={wide ? total : null}
            midnights={midnights}
          />

          <GuideBands
            parts={bandRows}
            originMs={originMs}
            lastMs={lastMs}
            shownFromMs={view.startMs}
            shownToMs={lanesToMs}
            onRetry={onRetry}
            pxPerMs={pxPerMs}
          />

          {(() => {
            let placeholderSlot = 0;
            return virtualRows.map((virtualRow) => {
              const row = rowAt(virtualRow.index);
              if (!row) {
                const slot = placeholderSlot++;
                return (
                  <GuideRowPlaceholder
                    key={`placeholder:${slot}`}
                    index={virtualRow.index}
                    top={virtualRow.start}
                    height={rowHeight}
                    laneWidth={laneWidth}
                    loadingLabel={loadingLabel}
                  />
                );
              }
              const channelId = row.channel.id;
              const [from, to] = cellRangeWithin(row.cells, visibleFromMs, visibleToMs);
              const holdsTabStop = tabStop?.channelId === channelId;
              return (
                <GuideRowView
                  key={channelId}
                  row={row}
                  index={virtualRow.index}
                  top={virtualRow.start}
                  height={rowHeight}
                  from={from}
                  to={to}
                  tabStopId={holdsTabStop ? tabStopId : null}
                  selectedKey={selection?.channelId === channelId ? selection.cellKey : null}
                  viewportLeft={viewLeftPx}
                  nowMs={nowMs}
                  guideStartMs={originMs}
                  summaries={heldOf(virtualRow.index)?.summaries ?? guide.summaries}
                  timeZone={timeZone}
                  pxPerMs={pxPerMs}
                  laneWidth={laneWidth}
                  wide={wide}
                  compact={compact}
                  handlers={handlers}
                />
              );
            });
          })()}
        </div>
      </div>
      {wide ? <GuideColumnResizer width={channelWidth} /> : null}
    </div>
  );
});
