import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { hashKey, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import { isTVDisabled } from "@/api/v2/tv";
import {
  GUIDE_PRIORITY_AHEAD,
  useLineupKey,
  GUIDE_PRIORITY_VISIBLE,
  currentLineupRevision,
  guideBlockReads,
  tvGuideBlockQuery,
  tvKeys,
  tvRowOfQuery,
  useTVProfileId,
  type GuideBlockSpec,
} from "@/hooks/queries/tv";
import { useRealtimeConnectionState } from "@/components/realtimeEventsContext";
import { GUIDE_STEP_MS } from "@/lib/tv/guide";
import { serverClockOffsetMs } from "@/lib/tv/serverClock";
import {
  GUIDE_BLOCK_ROWS,
  blocksOfRows,
  followsPrograms,
  guideFilterKey,
  type GuideBlock,
  type GuideListFilter,
} from "@/lib/tv/guideBlocks";
import type { GuideSheet, SheetBlock } from "@/lib/tv/guideSheet";
import {
  GUIDE_KEEP_MS,
  guideFrame,
  joinGuideWindows,
  neededStretches,
  stretchAt,
  stretchSpan,
  type GuideFrame,
  type GuideSpan,
  type StretchRange,
} from "@/lib/tv/guideTimeline";

/** How long a view must stay put before what it shows is read; a held key or a fast scroll reads where it stops. */
export const GUIDE_SETTLE_MS = 120;
/** A view that comes after this long without moving is read at once: a click, a jump, the first look. */
export const GUIDE_QUIET_MS = 250;
/**
 * A view that has kept moving this long (a held key, a long drag) must stay
 * put for `GUIDE_HELD_SETTLE_MS` instead when steps arrive slowly (held keys),
 * or `GUIDE_RAPID_SETTLE_MS` when steps arrive every frame or two (dragging
 * the scrollbar or wheel scrolling).
 */
const GUIDE_HELD_MS = 300;
export const GUIDE_HELD_SETTLE_MS = 250;
const GUIDE_RAPID_STEP_MS = 80;
const GUIDE_RAPID_SETTLE_MS = 60;
/** Blocks read ahead past the ones on screen, in the direction the view last moved. */
const AHEAD_BLOCKS = 2;
/** A block on screen that holds now is read again when the tab comes back, once its answer is this old. */
const GUIDE_BLOCK_NOW_STALE_MS = 60 * 1000;
/**
 * While the events socket is down no event says the schedule changed: what
 * holds now is read again this often. Schedules change at a source's refresh,
 * hours apart; five minutes keeps a guide left open close to them for one or
 * two small reads, and the socket is down rarely and briefly.
 */
const GUIDE_NOW_FALLBACK_MS = 5 * 60 * 1000;
const GUIDE_NOW_CHECK_MS = 60 * 1000;
/** How long the page must be idle before reading ahead. */
const AHEAD_IDLE_MS = 300;
/** Blocks drawn above and below the ones on screen, of those read: a fast scroll finds them drawn. */
const SHEET_BLOCKS = 4;
/** The rows a view is assumed to show before the grid says. */
const FIRST_ROWS = 20;

/** Where the view is: the time and the rows on screen. */
interface Reach {
  /** The stretches on screen. */
  stretches: StretchRange;
  /** The stretch that holds the left edge of the screen: the time each block is drawn around. */
  focus: number;
  /** The blocks on screen. */
  blocks: { from: number; to: number };
  /** -1 when the view last moved up the list, 1 down, 0 not yet. */
  down: -1 | 0 | 1;
  /** -1 when the view last moved back in time, 1 forward, 0 not yet. */
  later: -1 | 0 | 1;
  /** The stretches the view is near: on screen, an hour ahead and half an hour behind. */
  near: StretchRange;
  /** The left edge of the time on screen. */
  fromMs: number;
  /** The stretches drawn: within `GUIDE_KEEP_MS` of the time on screen. */
  kept: StretchRange;
}

/** A block of the list over one stretch whose read failed, for the grid to say so where it is. */
export interface FailedPart {
  fromRow: number;
  toRow: number;
  span: GuideSpan;
}

export interface GuideSheetState {
  /** What the grid draws; undefined until the list's length is known. */
  sheet: GuideSheet | undefined;
  frame: GuideFrame;
  /** Nothing to show yet. */
  isPending: boolean;
  isFetching: boolean;
  /** The first read failed: there is nothing to show at all. */
  isError: boolean;
  error: unknown;
  /** Parts on screen whose read failed. */
  failed: FailedPart[];
  /** Program matches are still being indexed. */
  searchPartial: boolean;
  /** A read answered that TV channels are off. */
  disabled: boolean;
  /** The time the lanes show. */
  see: (view: GuideSpan) => void;
  /** The rows on screen, by their place in the list. */
  seeRows: (from: number, to: number) => void;
  /** Whether the viewer is actively dragging a scrollbar thumb; release flushes pending reads. */
  setDragging: (dragging: boolean) => void;
  /** Asks every failed part again now. */
  retry: () => void;
  /** Which list this is, and the row it opens at: the grid goes there when the list changes. */
  list: { key: string; row: number };
  /**
   * The lineup changed and the channel at the top of the screen moved: the
   * grid goes to its new place, so the viewer stays on it. A new `seq` for
   * each move.
   */
  moved: { index: number; seq: number } | null;
}

function sameReach(a: Reach, b: Reach) {
  return (
    a.focus === b.focus &&
    a.near.from === b.near.from &&
    a.kept.from === b.kept.from &&
    a.kept.to === b.kept.to &&
    a.near.to === b.near.to &&
    a.later === b.later &&
    a.stretches.from === b.stretches.from &&
    a.stretches.to === b.stretches.to &&
    a.blocks.from === b.blocks.from &&
    a.blocks.to === b.blocks.to
  );
}

function reachFor(
  frame: GuideFrame,
  view: GuideSpan,
  rows: { from: number; to: number },
  before: Reach | null,
): Reach {
  const stretches = {
    from: stretchAt(frame, view.fromMs),
    to: stretchAt(frame, Math.max(view.fromMs, view.toMs - 1)),
  };
  const blocks = blocksOfRows(rows.from, rows.to);
  const sign = (n: number) => (n > 0 ? 1 : n < 0 ? -1 : 0) as -1 | 0 | 1;
  return {
    stretches,
    focus: stretches.from,
    blocks,
    down: before ? sign(blocks.from - before.blocks.from) || before.down : 0,
    later: before ? sign(view.fromMs - before.fromMs) || before.later : 0,
    fromMs: view.fromMs,
    near: neededStretches(frame, view),
    kept: {
      from: stretchAt(frame, view.fromMs - GUIDE_KEEP_MS),
      to: stretchAt(frame, Math.max(view.fromMs, view.toMs + GUIDE_KEEP_MS - 1)),
    },
  };
}

/**
 * The Full Guide's schedule, read in blocks: a page of rows (`GUIDE_BLOCK_ROWS`)
 * over one stretch of time (see `guideTimeline`), each its own cached read. What
 * is on screen is read first, one or two blocks at any lineup size; the blocks
 * beside it, and the stretches before and after it, are read ahead while the
 * page is idle. Nothing reads the whole lineup: the grid is laid out from the
 * list's length (`position.total`), and a row is drawn as a placeholder until
 * its block is read.
 *
 * - A view that moves fast (a held arrow key, a fast scroll) is read where it
 *   stops: reads wait until it has been still for `GUIDE_SETTLE_MS`, and a
 *   block that left the screen before its read is not read, or is cut short.
 * - Each block is read once. It is read again when the schedule or the lineup
 *   changes (only the ones on screen at once, the others when next shown), and
 *   on focus when its stretch holds now and its read is a minute old.
 * - At most `GUIDE_BLOCKS_KEPT` blocks are kept; the ones used longest ago go.
 * - Every filter and search is its own list with its own blocks, so going back
 *   to one shows what was read for it at once.
 *
 * `spanMs` is how much time the grid's width shows; nothing is read before it
 * is known. `openRow` is the row the grid opens at (the channel watched last);
 * undefined while it is being found.
 */
export function useGuideSheet(
  filter: GuideListFilter,
  nowMs: number,
  spanMs: number | null,
  openRow: number | null | undefined,
  options: { enabled?: boolean } = {},
): GuideSheetState {
  const enabled = options.enabled ?? true;
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const filterKey = guideFilterKey(filter);
  const { collectionId, favoritesOnly, includePersonal, personalOnly, group, kind, q } = filter;
  const follows = followsPrograms(filter);
  // Blocks are asked for under the lineup the cache holds: another lineup's
  // answers are under keys this view does not read. A hidden tab keeps the
  // lineup it shows: a change heard meanwhile is read when it is back, as
  // every other reload is, not at once in the background.
  const heldRevision = useLineupKey();
  const hidden = usePageHidden();
  const [revision, setRevision] = useState(heldRevision);
  if (revision !== heldRevision && !hidden) setRevision(heldRevision);

  // The stretches, and the span of what the server keeps, stay where they
  // were when the guide opened: the grid is laid out over that span, and
  // nothing in it may move under the viewer.
  const [frame] = useState<GuideFrame>(() => guideFrame(nowMs));

  const [reach, setReach] = useState<Reach | null>(null);
  // The latest view and rows the grid told, read when the view settles.
  const viewRef = useRef<GuideSpan | null>(null);
  const rowsRef = useRef<{ from: number; to: number } | null>(null);
  if (reach === null && enabled && spanMs !== null && openRow !== undefined) {
    // The guide opens a little before now and shows `spanMs` from there; a
    // list shown later (a search) opens on the time the view is at.
    const fromMs = frame.anchorMs + GUIDE_STEP_MS;
    viewRef.current ??= { fromMs, toMs: Math.max(fromMs, nowMs) + spanMs };
    // Opened at a channel further down, the rows around it.
    rowsRef.current ??=
      openRow === null
        ? { from: 0, to: FIRST_ROWS }
        : { from: Math.max(0, openRow - FIRST_ROWS / 2), to: openRow + FIRST_ROWS / 2 };
    setReach(reachFor(frame, viewRef.current, rowsRef.current, null));
  }
  // A list put away forgets its rows: shown again, it opens at its start.
  if (!enabled) rowsRef.current = null;
  if (reach !== null && !enabled) setReach(null);
  // Another list (a filter, a search) opens at its start, at the time the view is at.
  const [listKey, setListKey] = useState(filterKey);
  const listChanged = listKey !== filterKey;
  if (listChanged) {
    setListKey(filterKey);
    rowsRef.current = { from: 0, to: FIRST_ROWS };
    if (reach !== null && viewRef.current) {
      setReach(reachFor(frame, viewRef.current, rowsRef.current, null));
    }
  }

  // The blocks currently on screen, updated immediately on block change so already-cached
  // blocks render on the next frame instead of waiting out the network settle timer.
  const [shownBlocks, setShownBlocks] = useState<{ from: number; to: number } | null>(null);
  if (!enabled && shownBlocks !== null) setShownBlocks(null);
  if (listChanged && shownBlocks !== null) setShownBlocks(null);

  const settleRef = useRef<{
    timer: ReturnType<typeof setTimeout> | undefined;
    lastMs: number;
    /** When the view began to move, since it was last still. */
    movingSinceMs: number;
    /** Smoothed gap between consecutive scroll/key steps in the current motion. */
    stepMs: number;
  }>({ timer: undefined, lastMs: 0, movingSinceMs: 0, stepMs: 0 });
  const reachRef = useRef<Reach | null>(null);
  reachRef.current = reach;
  const draggingRef = useRef(false);
  const resumeAheadRef = useRef<(() => void) | null>(null);
  const applySettled = useCallback(() => {
    const state = settleRef.current;
    clearTimeout(state.timer);
    state.timer = undefined;
    state.lastMs = Date.now();
    const view = viewRef.current;
    const rows = rowsRef.current;
    if (!view || !rows) return;
    let changed = false;
    setReach((current) => {
      if (!current) return current;
      const next = reachFor(frame, view, rows, current);
      if (sameReach(next, current)) return current;
      changed = true;
      reachRef.current = next;
      return next;
    });
    if (!changed) resumeAheadRef.current?.();
  }, [frame]);
  const setDragging = useCallback(
    (dragging: boolean) => {
      if (draggingRef.current === dragging) return;
      draggingRef.current = dragging;
      if (!dragging && settleRef.current.timer !== undefined) {
        applySettled();
      }
    },
    [applySettled],
  );
  const settle = useCallback(() => {
    if (!enabled) return;
    const state = settleRef.current;
    const at = Date.now();
    const gap = at - state.lastMs;
    const quiet = !draggingRef.current && gap >= GUIDE_QUIET_MS && state.timer === undefined;
    if (gap >= GUIDE_QUIET_MS) {
      state.movingSinceMs = at;
      state.stepMs = 0;
    } else if (state.lastMs > 0) {
      state.stepMs = state.stepMs === 0 ? gap : state.stepMs * 0.6 + gap * 0.4;
    }
    state.lastMs = at;
    const current = reachRef.current;
    const view = viewRef.current;
    const rows = rowsRef.current;
    if (
      current &&
      view &&
      rows &&
      sameReach(reachFor(frame, view, rows, current), current) &&
      state.timer === undefined
    ) {
      return;
    }
    clearTimeout(state.timer);
    if (quiet) {
      applySettled();
      return;
    }
    const held = at - state.movingSinceMs > GUIDE_HELD_MS;
    const waitMs = draggingRef.current
      ? GUIDE_HELD_SETTLE_MS
      : held
        ? state.stepMs >= GUIDE_RAPID_STEP_MS
          ? GUIDE_HELD_SETTLE_MS
          : GUIDE_RAPID_SETTLE_MS
        : GUIDE_SETTLE_MS;
    state.timer = setTimeout(applySettled, waitMs);
  }, [applySettled, enabled, frame]);
  useEffect(() => () => clearTimeout(settleRef.current.timer), []);
  const see = useCallback(
    (view: GuideSpan) => {
      viewRef.current = view;
      settle();
    },
    [settle],
  );
  const seeRows = useCallback(
    (from: number, to: number) => {
      const before = rowsRef.current;
      if (before && before.from === from && before.to === to) return;
      rowsRef.current = { from, to };
      if (enabled) {
        const nextBlocks = blocksOfRows(from, to);
        const currentReach = reachRef.current;
        // Show cached rows immediately. On a miss, release the previous
        // range so a jump cannot keep distant rows mounted as tab stops.
        let hasCached = false;
        if (currentReach) {
          const span = stretchSpan(frame, currentReach.focus);
          for (let block = nextBlocks.from; block <= nextBlocks.to; block++) {
            const key = tvKeys.guideBlock(
              profileId,
              filterKey,
              revision,
              span.fromMs,
              span.toMs,
              block,
            );
            if (queryClient.getQueryData(key) !== undefined) {
              hasCached = true;
              break;
            }
          }
        }
        if (hasCached) {
          setShownBlocks((current) =>
            current && current.from === nextBlocks.from && current.to === nextBlocks.to
              ? current
              : nextBlocks,
          );
        } else {
          setShownBlocks(null);
        }
      }
      settle();
    },
    [enabled, filterKey, frame, profileId, queryClient, revision, settle],
  );

  // The list's length, from the latest block read of this list.
  const [version, setVersion] = useState(0);
  useEffect(() => {
    if (!enabled) return;
    // Any block of this profile whose data arrived or was dropped draws the sheet again.
    const root = tvKeys.guideBlocks(profileId);
    return queryClient.getQueryCache().subscribe((event) => {
      if (event.type !== "updated" && event.type !== "removed" && event.type !== "added") return;
      const key = event.query.queryKey;
      if (!root.every((part, index) => key[index] === part) || key[root.length] !== filterKey)
        return;
      if (event.type === "updated" && event.action.type !== "success") return;
      if (
        (event.type === "added" || event.type === "removed") &&
        event.query.state.data === undefined
      )
        return;
      setVersion((value) => value + 1);
    });
  }, [enabled, filterKey, profileId, queryClient]);

  const specOf = useCallback(
    (block: number, stretch: number): GuideBlockSpec => {
      const span = stretchSpan(frame, stretch);
      return {
        collectionId,
        favoritesOnly,
        includePersonal,
        personalOnly,
        group,
        kind,
        q,
        filterKey,
        revision,
        startMs: span.fromMs,
        endMs: span.toMs,
        block,
      };
    },
    [
      collectionId,
      favoritesOnly,
      includePersonal,
      personalOnly,
      filterKey,
      frame,
      group,
      kind,
      q,
      revision,
    ],
  );
  const keyOf = useCallback(
    (spec: GuideBlockSpec) =>
      hashKey(
        tvKeys.guideBlock(
          profileId,
          spec.filterKey,
          spec.revision,
          spec.startMs,
          spec.endMs,
          spec.block,
        ),
      ),
    [profileId],
  );
  // Scan cached blocks for this list once per version bump instead of repeating
  // full QueryCache findAll() traversals for revision, total and sheet assembly.
  const cachedBlocks = useMemo(() => {
    if (!enabled) return [];
    void version;
    const entries: { hash: string; data: GuideBlock; updatedAt: number }[] = [];
    for (const query of queryClient.getQueryCache().findAll({
      queryKey: [...tvKeys.guideBlocks(profileId), filterKey],
    })) {
      const data = query.state.data as GuideBlock | undefined;
      if (data) entries.push({ hash: query.queryHash, data, updatedAt: query.state.dataUpdatedAt });
    }
    return entries;
  }, [enabled, filterKey, profileId, queryClient, version]);
  const latest = useMemo(() => {
    if (cachedBlocks.length === 0) return undefined;
    const current = currentLineupRevision(queryClient, profileId);
    let drawnRev: string | undefined;
    let revAt = -1;
    for (const entry of cachedBlocks) {
      if (entry.data.lineupRevision === current) {
        drawnRev = current;
        break;
      }
      if (entry.updatedAt > revAt) {
        revAt = entry.updatedAt;
        drawnRev = entry.data.lineupRevision;
      }
    }
    let at = -1;
    let found: GuideBlock | undefined;
    for (const entry of cachedBlocks) {
      if (entry.data.lineupRevision === drawnRev && entry.updatedAt > at) {
        at = entry.updatedAt;
        found = entry.data;
      }
    }
    return found;
  }, [cachedBlocks, profileId, queryClient]);
  const total = latest?.total;
  const searchRevision = latest?.searchRevision;

  // The lineup changed: the channel the viewer looked at may be at another
  // row now. Until it is found (one small read, by its id) nothing is read
  // and the blocks of the old lineup stay drawn, whole.
  const [relocating, setRelocating] = useState<{ channelId: string; index: number } | null>(null);
  const [moved, setMoved] = useState<{ index: number; seq: number } | null>(null);
  const anchorRef = useRef<{ channelId: string; index: number } | null>(null);
  // A list put away, or another list, has no channel of the last one to follow.
  if (!enabled || listChanged) {
    anchorRef.current = null;
    if (relocating !== null) setRelocating(null);
  }
  const [seenRevision, setSeenRevision] = useState(revision);
  if (seenRevision !== revision) {
    setSeenRevision(revision);
    const anchor = anchorRef.current;
    // The key moves only when the revision changes (not when the first one is
    // heard): the lineup changed under the rows on screen.
    if (enabled && anchor && anchor.index > 0) setRelocating(anchor);
  }
  const rowOf = tvRowOfQuery(queryClient, profileId, filter, relocating?.channelId ?? "");
  const relocation = useQuery({
    ...rowOf,
    // The answer is for this lineup: one from before the change is not it.
    queryKey: [...rowOf.queryKey, revision] as const,
    enabled: relocating !== null,
    staleTime: Infinity,
  });
  const [relocatedTotal, setRelocatedTotal] = useState<{ revision: string; total: number } | null>(
    null,
  );
  if (relocating && (relocation.data !== undefined || relocation.isError)) {
    setRelocating(null);
    const found = relocation.data;
    // The list's length under the new lineup: no block of it is read yet.
    if (found?.total !== undefined) setRelocatedTotal({ revision, total: found.total });
    // With none the channel is gone from the list: the viewer stays on the row they were at.
    const index = found?.index;
    if (index != null && index !== relocating.index && rowsRef.current) {
      const shift = index - relocating.index;
      rowsRef.current = {
        from: Math.max(0, rowsRef.current.from + shift),
        to: Math.max(0, rowsRef.current.to + shift),
      };
      setMoved((current) => ({ index: rowsRef.current!.from, seq: (current?.seq ?? 0) + 1 }));
      if (reach !== null && viewRef.current) {
        setReach(reachFor(frame, viewRef.current, rowsRef.current, reach));
      }
    }
  }

  // The list's length under the lineup the cache holds: as a block of it
  // said, or the read that found the viewer's channel. The blocks drawn can
  // be of the lineup before, whose length says nothing of this one: with
  // neither, the rows the grid shows are read, wherever they are.
  const readTotal = useMemo(() => {
    if (!enabled) return undefined;
    const current = currentLineupRevision(queryClient, profileId);
    let own: number | undefined;
    if (current !== undefined) {
      let at = -1;
      for (const entry of cachedBlocks) {
        if (entry.data.lineupRevision === current && entry.updatedAt > at) {
          at = entry.updatedAt;
          own = entry.data.total;
        }
      }
    }
    if (own !== undefined) return own;
    return relocatedTotal?.revision === revision ? relocatedTotal.total : undefined;
  }, [cachedBlocks, enabled, profileId, queryClient, relocatedTotal, revision]);

  // The blocks on screen, read now.
  const visible = useMemo(() => {
    if (!reach || relocating) return [];
    const parts: { block: number; stretch: number }[] = [];
    const lastBlock =
      readTotal === undefined ? reach.blocks.to : Math.min(reach.blocks.to, lastBlockOf(readTotal));
    for (let block = Math.min(reach.blocks.from, lastBlock); block <= lastBlock; block++) {
      for (let stretch = reach.stretches.from; stretch <= reach.stretches.to; stretch++) {
        parts.push({ block, stretch });
      }
    }
    return parts;
  }, [reach, readTotal, relocating]);
  const results = useQueries({
    queries: visible.map(({ block, stretch }) => ({
      ...tvGuideBlockQuery(queryClient, profileId, specOf(block, stretch), GUIDE_PRIORITY_VISIBLE),
    })),
  });
  // A block read ahead that came on screen before its turn goes first now.
  useEffect(() => {
    const reads = guideBlockReads(queryClient);
    for (const { block, stretch } of visible) {
      reads.limiter.raise(keyOf(specOf(block, stretch)), GUIDE_PRIORITY_VISIBLE);
    }
  }, [keyOf, queryClient, specOf, visible]);

  // A search's matches change as programs start and end, and its blocks are
  // read again each on its own. The ones on screen that are of another order
  // than the newest answer are read again at once, each once: an order that
  // keeps changing waits for the blocks' own next reads.
  const reorderedRef = useRef(new Set<string>());
  const outOfOrder = (searchRevision === undefined ? [] : visible).flatMap((part, index) => {
    const hash = keyOf(specOf(part.block, part.stretch));
    const data = cachedBlocks.find((entry) => entry.hash === hash)?.data;
    return data &&
      data.lineupRevision === latest?.lineupRevision &&
      data.searchRevision !== searchRevision
      ? [{ hash, result: results[index] }]
      : [];
  });
  // Until they are in, the sheet stays as it was, whole.
  const reordering = outOfOrder.some(
    ({ hash, result }) => result?.isFetching || !reorderedRef.current.has(hash),
  );
  useEffect(() => {
    if (outOfOrder.length === 0) reorderedRef.current.clear();
    for (const { hash, result } of outOfOrder) {
      if (reorderedRef.current.has(hash)) continue;
      reorderedRef.current.add(hash);
      void result?.refetch({ cancelRefetch: false });
    }
  });

  // What holds now is read again by this hook: the app reads nothing again on
  // focus by itself. When the tab comes back, a block on screen whose stretch
  // holds now and whose answer is a minute old; while the events socket is
  // down, the same every five minutes, since no event can say what changed.
  // Nothing while the tab is hidden, or the socket is up and quiet.
  // Up or not: a socket that keeps trying (connecting, disconnected, again)
  // is down all along, and its every try must not start the wait over.
  const socketLive = useRealtimeConnectionState() === "live";
  const nowPartsRef = useRef<() => { refetch: () => unknown; answeredAtMs: number }[]>(() => []);
  useEffect(() => {
    nowPartsRef.current = () => {
      const at = Date.now() + serverClockOffsetMs();
      return visible.flatMap(({ stretch }, index) => {
        const span = stretchSpan(frame, stretch);
        const result = results[index];
        return result?.isSuccess && span.fromMs <= at && at < span.toMs
          ? [
              {
                refetch: () => result.refetch({ cancelRefetch: false }),
                answeredAtMs: result.dataUpdatedAt,
              },
            ]
          : [];
      });
    };
  });
  useEffect(() => {
    // A list put away (a search not shown) reads nothing again.
    if (!enabled || follows) return;
    const readAgain = (olderThanMs: number) => {
      if (document.visibilityState === "hidden") return;
      for (const part of nowPartsRef.current()) {
        if (Date.now() - part.answeredAtMs >= olderThanMs) void part.refetch();
      }
    };
    const onBack = () => readAgain(GUIDE_BLOCK_NOW_STALE_MS);
    document.addEventListener("visibilitychange", onBack);
    window.addEventListener("focus", onBack);
    const timer = socketLive
      ? undefined
      : setInterval(() => readAgain(GUIDE_NOW_FALLBACK_MS), GUIDE_NOW_CHECK_MS);
    return () => {
      document.removeEventListener("visibilitychange", onBack);
      window.removeEventListener("focus", onBack);
      clearInterval(timer);
    };
  }, [enabled, follows, socketLive]);

  // Reading ahead, once what is on screen is in and the page is idle.
  const visibleSettled = results.every(
    (result) => result.isSuccess && result.fetchStatus !== "fetching",
  );
  const aheadRef = useRef(new Set<string>());
  const stopAhead = useCallback(
    (hash: string) => {
      const query = queryClient.getQueryCache().get(hash);
      if (query && query.getObserversCount() === 0 && query.state.fetchStatus === "fetching") {
        void query.cancel({ revert: true });
      }
    },
    [queryClient],
  );
  useEffect(() => {
    // A list put away wants nothing ahead: what it still reads is stopped.
    if (!reach) {
      for (const hash of aheadRef.current) stopAhead(hash);
      aheadRef.current.clear();
      return;
    }
    // Nothing ahead while the viewer's channel is being found: the rows to
    // read around are not known, and a block of the new lineup read early
    // would take the place of the rows on screen.
    if (relocating) return;
    const wanted = new Map<string, { block: number; stretch: number }>();
    const total = readTotal;
    // A list with no channel has nothing to read ahead.
    if (total !== undefined && total > 0) {
      const add = (block: number, stretch: number) => {
        if (block < 0 || block > lastBlockOf(total)) return;
        const span = stretchSpan(frame, stretch);
        if (span.toMs <= span.fromMs || span.fromMs < frame.minMs || span.toMs > frame.maxMs)
          return;
        wanted.set(keyOf(specOf(block, stretch)), { block, stretch });
      };
      // The blocks above and below, more of them the way the view moves.
      const below = reach.down >= 0 ? AHEAD_BLOCKS : 1;
      const above = reach.down <= 0 ? AHEAD_BLOCKS : 1;
      for (let step = 1; step <= Math.max(below, above); step++) {
        for (let stretch = reach.stretches.from; stretch <= reach.stretches.to; stretch++) {
          if (step <= below) add(reach.blocks.to + step, stretch);
          if (step <= above) add(reach.blocks.from - step, stretch);
        }
      }
      // The stretch after the ones on screen, for the blocks on screen; the
      // one before when the view goes back in time or comes near its start.
      const back = reach.later < 0 || reach.near.from < reach.stretches.from;
      for (
        let block = reach.blocks.from;
        block <= Math.min(reach.blocks.to, lastBlockOf(total));
        block++
      ) {
        add(block, reach.stretches.to + 1);
        if (back) add(block, reach.stretches.from - 1);
      }
    }
    // A read ahead that is no longer wanted is stopped, unless something
    // shows it; one still wanted stays tracked, whatever happens next.
    for (const hash of aheadRef.current) {
      if (wanted.has(hash)) continue;
      stopAhead(hash);
      aheadRef.current.delete(hash);
    }
    if (!visibleSettled || wanted.size === 0) {
      resumeAheadRef.current = null;
      return;
    }
    let idle: number | undefined;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const start = () => {
      idle = undefined;
      // A hidden tab or an active scroll reads nothing ahead; settled scrolls re-arm it.
      if (document.visibilityState === "hidden" || settleRef.current.timer !== undefined) return;
      for (const [hash, { block, stretch }] of wanted) {
        const query = queryClient.getQueryCache().get(hash);
        if (query?.state.data !== undefined && !query.isStale()) continue;
        aheadRef.current.add(hash);
        void queryClient
          .prefetchQuery(
            tvGuideBlockQuery(queryClient, profileId, specOf(block, stretch), GUIDE_PRIORITY_AHEAD),
          )
          .catch(() => {});
      }
    };
    const arm = () => {
      if (settleRef.current.timer !== undefined) return;
      if (typeof requestIdleCallback === "function") {
        if (idle !== undefined) cancelIdleCallback(idle);
        idle = requestIdleCallback(start, { timeout: 1000 });
      } else start();
    };
    const schedule = () => {
      clearTimeout(timer);
      timer = setTimeout(arm, AHEAD_IDLE_MS);
    };
    resumeAheadRef.current = schedule;
    schedule();
    const onVisible = () => {
      if (document.visibilityState !== "hidden") arm();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      if (resumeAheadRef.current === schedule) resumeAheadRef.current = null;
      clearTimeout(timer);
      if (idle !== undefined) cancelIdleCallback(idle);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [
    frame,
    keyOf,
    profileId,
    queryClient,
    reach,
    readTotal,
    relocating,
    specOf,
    stopAhead,
    visibleSettled,
  ]);
  // What is read ahead stops with the guide.
  useEffect(
    () => () => {
      for (const hash of aheadRef.current) stopAhead(hash);
      aheadRef.current.clear();
    },
    [stopAhead],
  );

  // The sheet: every block of this list read, around the stretch the view is at.
  const joinedRef = useRef(new Map<number, { parts: GuideBlock[]; joined: SheetBlock }>());
  const prevSheetRef = useRef<GuideSheet | undefined>(undefined);
  if (listChanged) prevSheetRef.current = undefined;
  const sheet = useMemo<GuideSheet | undefined>(() => {
    if (!reach || total === undefined) {
      prevSheetRef.current = undefined;
      return undefined;
    }
    if (reordering && prevSheetRef.current) return prevSheetRef.current;
    const reads = guideBlockReads(queryClient);
    const drawnRevision = latest?.lineupRevision;
    const byBlock = new Map<number, Map<number, GuideBlock>>();
    const now = Date.now();
    // Stretches this far from the one the view is at are not drawn: the timeline's own keep.
    for (const { hash, data } of cachedBlocks) {
      if (data.lineupRevision !== drawnRevision || data.searchRevision !== searchRevision) continue;
      const stretch = stretchAt(frame, data.startMs);
      // Blocks far from the rows on screen are kept, not drawn.
      const nearReach =
        data.block >= reach.blocks.from - SHEET_BLOCKS &&
        data.block <= reach.blocks.to + SHEET_BLOCKS;
      const nearShown =
        shownBlocks !== null &&
        data.block >= shownBlocks.from - SHEET_BLOCKS &&
        data.block <= shownBlocks.to + SHEET_BLOCKS;
      if (!nearReach && !nearShown) {
        continue;
      }
      let stretches = byBlock.get(data.block);
      if (!stretches) byBlock.set(data.block, (stretches = new Map()));
      stretches.set(stretch, data);
      reads.used.set(hash, now);
    }
    const blocks: SheetBlock[] = [];
    const joined = new Map<number, { parts: GuideBlock[]; joined: SheetBlock }>();
    // The block the view is at.
    let primary: GuideBlock | undefined;
    for (const [block, stretches] of [...byBlock].sort((a, b) => a[0] - b[0])) {
      // Drawn around the stretch the view is at, or the read one nearest it.
      // With none read near the view (a jump), the nearest still names the
      // block's channels: the rows stay, and their lanes say the time is on
      // its way.
      let lead: number | undefined;
      for (const stretch of stretches.keys()) {
        if (lead === undefined || Math.abs(stretch - reach.focus) < Math.abs(lead - reach.focus)) {
          lead = stretch;
        }
      }
      if (lead === undefined) continue;
      const head = stretches.get(lead)!;
      const near = lead >= reach.kept.from && lead <= reach.kept.to;
      let from = lead;
      let to = lead;
      // Stretches near the view, of one lineup, are drawn as one timeline.
      const same = (stretch: number) =>
        near &&
        stretch >= reach.kept.from &&
        stretch <= reach.kept.to &&
        stretches.get(stretch)?.lineupRevision === head.lineupRevision;
      while (same(from - 1)) from--;
      while (same(to + 1)) to++;
      const parts: GuideBlock[] = [];
      for (let stretch = from; stretch <= to; stretch++) parts.push(stretches.get(stretch)!);
      const before = joinedRef.current.get(block);
      const unchanged =
        before &&
        before.parts.length === parts.length &&
        before.parts.every((part, i) => part === parts[i]);
      const window = unchanged
        ? before.joined
        : { ...joinGuideWindows(parts, before?.joined, head), offset: head.offset };
      joined.set(block, { parts, joined: window });
      blocks.push(window);
      if (!primary || block <= reach.blocks.from) primary = head;
    }
    joinedRef.current = joined;
    const activeFrom = shownBlocks?.from ?? reach.blocks.from;
    const shown =
      blocks.find((block) => block.offset >= activeFrom * GUIDE_BLOCK_ROWS) ?? blocks[0];
    const lineupRevision = primary?.lineupRevision ?? "";
    const startMs = shown?.startMs ?? stretchSpan(frame, reach.focus).fromMs;
    const endMs = shown?.endMs ?? stretchSpan(frame, reach.focus).toMs;
    const prev = prevSheetRef.current;
    if (
      prev &&
      prev.total === total &&
      prev.lineupRevision === lineupRevision &&
      prev.startMs === startMs &&
      prev.endMs === endMs &&
      prev.blocks.length === blocks.length &&
      prev.blocks.every((block, index) => block === blocks[index])
    ) {
      return prev;
    }
    const summaries: GuideSheet["summaries"] = {};
    for (const block of blocks) Object.assign(summaries, block.summaries);
    const next: GuideSheet = {
      total,
      blocks,
      lineupRevision,
      summaries,
      startMs,
      endMs,
    };
    prevSheetRef.current = next;
    return next;
  }, [
    cachedBlocks,
    frame,
    latest,
    queryClient,
    reach,
    reordering,
    searchRevision,
    shownBlocks,
    total,
  ]);

  // Leave failed parts in place until the viewer retries them.
  const failing = visible.filter((_, index) => {
    const result = results[index];
    return result?.isError && !isTVDisabled(result.error);
  });
  const failedKey = failing.map(({ block, stretch }) => `${block}:${stretch}`).join(",");
  const failed = useMemo<FailedPart[]>(
    () =>
      failedKey === ""
        ? []
        : failedKey.split(",").map((part) => {
            const [block, stretch] = part.split(":").map(Number) as [number, number];
            return {
              fromRow: block * GUIDE_BLOCK_ROWS,
              toRow: (block + 1) * GUIDE_BLOCK_ROWS,
              span: stretchSpan(frame, stretch),
            };
          }),
    [failedKey, frame],
  );
  const retryRef = useRef(() => {});
  useEffect(() => {
    retryRef.current = () => {
      for (const result of results)
        if (result.isError) void result.refetch({ cancelRefetch: false });
    };
  });
  // The channel the viewer looks at: the first row read at the top of the screen.
  useEffect(() => {
    const rows = rowsRef.current;
    if (!sheet || !rows || relocating) return;
    for (const block of sheet.blocks) {
      const at = Math.max(rows.from, block.offset);
      if (at <= rows.to && at < block.offset + block.rows.length) {
        anchorRef.current = { channelId: block.rows[at - block.offset]!.channel.id, index: at };
        return;
      }
    }
  });

  // With nothing to show at all (the first read failed), the failure is the page's.
  const first = results.find((result) => result.isError);
  const nothing =
    !sheet?.total &&
    first !== undefined &&
    !results.some((result) => result.isPending && result.isFetching);
  const listRow = rowsRef.current?.from ?? 0;
  const list = useMemo(() => ({ key: filterKey, row: listRow }), [filterKey, listRow]);
  return {
    sheet,
    frame,
    isPending: sheet === undefined && !nothing,
    isFetching: results.some((result) => result.isFetching),
    isError: nothing,
    error: nothing ? first.error : null,
    disabled: results.some((result) => result.isError && isTVDisabled(result.error)),
    failed,
    searchPartial: latest?.searchPartial ?? false,
    see,
    seeRows,
    setDragging,
    retry: useCallback(() => {
      retryRef.current();
    }, []),
    list,
    moved,
  };
}

function lastBlockOf(total: number): number {
  return Math.max(0, Math.ceil(total / GUIDE_BLOCK_ROWS) - 1);
}

const subscribeVisibility = (listener: () => void) => {
  document.addEventListener("visibilitychange", listener);
  return () => document.removeEventListener("visibilitychange", listener);
};

/** Whether the tab is hidden, following it as it changes. */
function usePageHidden(): boolean {
  return useSyncExternalStore(
    subscribeVisibility,
    () => document.visibilityState === "hidden",
    () => false,
  );
}
