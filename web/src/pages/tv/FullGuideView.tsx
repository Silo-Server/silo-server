import {
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
} from "react";
import { Link, useNavigate } from "react-router";
import { ChevronLeft, ChevronRight, Clock, Info, PanelRight, Play, X } from "lucide-react";
import { toast } from "sonner";
import { v2ErrorText } from "@/api/v2/request";
import type { TVChannel, TVProgramSummary } from "@/api/v2/tv";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { channelName, SEPARATOR, watchHref } from "@/components/tv/channelName";
import { GuideGrid, type GuideSelection } from "@/components/tv/GuideGrid";
import { GuideHoverCard, type GuideHoverHandle } from "@/components/tv/GuideHoverCard";
import type { GuideHover } from "@/components/tv/GuideRow";
import { guideLaneScale, type GuidePosition } from "@/components/tv/guideScale";
import { OVER_ARTWORK_BUTTON, panelOfCell, playingInBlock } from "@/components/tv/panelData";
import { useDockedChannelId } from "@/components/tv/useDockedChannelId";
import { useWatchEntry } from "@/components/tv/watchEntry";
import { ProgramPanel } from "@/components/tv/ProgramPanel";
import { ProgramSheet } from "@/components/tv/ProgramSheet";
import { clockTimes } from "@/components/tv/programText";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Skeleton } from "@/components/ui/skeleton";
import { useSettingValue } from "@/hooks/queries/settingValues";
import { useSetTVFavorite, useTVProfileId, useTVRowOf } from "@/hooks/queries/tv";
import { useDebounce } from "@/hooks/useDebounce";
import { useFillViewport } from "@/hooks/useFillViewport";
import { useGuideColorBy } from "@/hooks/useGuideColorBy";
import { useGuideSheet } from "@/hooks/useGuideSheet";
import { useTVPlaying } from "@/hooks/useTVPlaying";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { isRemoteBack } from "@/hooks/useRemoteBackKey";
import { useGuideColumnWidth } from "@/lib/tv/guideColumn";
import { useServerNow } from "@/hooks/useServerNow";
import { useAppLanguage, useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { knownChannelColor } from "@/lib/tv/channelColor";
import {
  cellIndexAt,
  guideCellKind,
  GUIDE_SHIFT_MS,
  GUIDE_STEP_MS,
  guideJumps,
  type GuideCell,
  type GuideRow,
} from "@/lib/tv/guide";
import { guideStepStart, type GuideSpan } from "@/lib/tv/guideTimeline";
import { heldOfRow, indexSheet, summariesOfRow } from "@/lib/tv/guideSheet";
import {
  readCompactRows,
  readGuideInspector,
  rememberCompactRows,
  rememberGuideInspector,
} from "@/lib/tv/guideView";
import { programHeading } from "@/lib/tv/onNow";
import { formatGuideDay, midnightsWithin, nextHourStart } from "@/lib/tv/timeZone";
import { programMatch, type GuideTarget } from "@/lib/tv/upcomingMatch";
import { cn } from "@/lib/utils";
import { GuideMatches, type GuideMatch } from "./GuideMatches";
import { GuideDisplayControls } from "./GuideDisplayControls";
import { GuideEmpty, GuideError, type GuideFilter } from "./GuideEmpty";

interface FullGuideViewProps {
  savedId?: string;
  short?: boolean;
  filter: GuideFilter;
  timeZone: string;
  onAllGroups?: () => void;
  /** Shows programs of every kind again. */
  onAllKinds?: () => void;
  onClearSearch?: () => void;
  /** Where the page was asked to open: a program a search found. */
  target?: GuideTarget;
  /** The viewer went to another time: the address no longer says where the guide is. */
  onTargetLeft?: () => void;
  /** A read answered that TV channels were turned off. */
  onDisabled: () => void;
}

const DAY_MS = 24 * 60 * 60 * 1000;

/**
 * The cell the viewer picked. A pick is that program or block, not a place
 * in the grid: it is kept as it was last seen, so the panel goes on showing
 * it while the time that holds it is not held, and nothing else is picked in
 * its stead.
 */
interface PickedCell extends GuideSelection {
  /** Where the cell started when it was picked. */
  atMs: number;
  /** It was on air when it was picked. */
  onAir: boolean;
  /** The row and the cell as last seen, and the summaries they were read with. */
  row: GuideRow;
  cell: GuideCell;
  summaries: Record<string, TVProgramSummary>;
}

/** What the panel shows: a cell in the held time, or a pick kept from time that is not. */
interface SelectedCell {
  row: GuideRow;
  cell: GuideCell;
  summaries: Record<string, TVProgramSummary>;
}

/** Where the view is, for the chips and for staying with the clock. */
type ViewMode =
  | {
      kind: "now";
      /** The left edge when following began; null until the grid says. */ fromMs: number | null;
    }
  | { kind: "jump"; atMs: number }
  | { kind: "free" };
// A scroll this small does not stop the guide following now, and one that
// ends this close to where Now would put it takes it up again.
const FOLLOW_TOLERANCE_MS = 15 * 60 * 1000;
// The grid arrives at a jump's instant to within a pixel or two.
const ARRIVED_MS = 60 * 1000;

// A search is sent to the server once typing pauses this long.
const SEARCH_SETTLE_MS = 250;
// How long a program named by an address or a search may take to be read.
const PICK_WAIT_MS = 10_000;

const chipClass = (active: boolean) =>
  cn(
    "focus-visible:ring-ring tv-touch inline-flex h-8 shrink-0 items-center rounded-full px-3.5 @max-[19rem]/tv:px-2 text-[0.8125rem] font-semibold tabular-nums transition-colors duration-150 outline-none focus-visible:ring-2",
    active
      ? "bg-primary text-primary-foreground"
      : "bg-surface text-muted-foreground hover:bg-surface-hover hover:text-foreground",
  );

/**
 * The Full Guide: every channel's schedule on a time grid that fills the
 * screen, with the selected program's details in a panel beside it. Where
 * there is no room for the panel, a bar under the grid names the selection and
 * opens its details in a sheet. Until the viewer picks a cell, the selection
 * is what is on now on the channel this device watched last.
 */
export function FullGuideView({
  savedId,
  short = false,
  filter,
  timeZone,
  onAllGroups,
  onAllKinds,
  onClearSearch,
  target,
  onTargetLeft,
  onDisabled,
}: FullGuideViewProps) {
  const t = useT();
  // Times come from plain helpers; follow language and clock-format changes.
  useAppLanguage();
  const navigate = useNavigate();
  const { collectionId, favoritesOnly, includePersonal, personalOnly, group, kind, search } =
    filter;
  // The panel needs room beside the grid; narrower screens get the bar.
  const roomy = useMediaQuery("(min-width: 1200px) and (min-height: 501px)", true);
  const wide = useMediaQuery("(min-width: 640px)", true);
  const profileId = useTVProfileId();
  const [compact, setCompact] = useState(() => readCompactRows(profileId));
  const scale = guideLaneScale(wide, compact);
  const channelWidth = useGuideColumnWidth(wide, scale.channelWidth);

  const nowMs = useServerNow();
  // Where the view is, as the chips say it: following now, at a time the
  // viewer jumped to, or wherever they scrolled.
  const [mode, setMode] = useState<ViewMode>({ kind: "now", fromMs: null });
  const [position, setPosition] = useState<GuidePosition>({ ms: null, seq: 0 });
  // How much time the grid's width shows, measured before anything is read
  // and whenever that width changes: a resize, the details panel opening or
  // closing, compact rows at phone width.
  const [spanMs, setSpanMs] = useState<number | null>(null);
  const gridWrapRef = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const element = gridWrapRef.current;
    const measure = () =>
      setSpanMs(Math.max(0, (element?.clientWidth ?? 0) - channelWidth) / scale.pxPerMs);
    measure();
    if (!element || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => observer.disconnect();
  }, [channelWidth, scale.pxPerMs]);
  // The grid's list: the filter, and the search of channels the server runs.
  // A search that is emptied is gone at once.
  const settledSearch = useDebounce(search.trim(), SEARCH_SETTLE_MS);
  const q = search.trim() === "" ? "" : settledSearch;
  const listFilter = useMemo(
    () => ({ collectionId, favoritesOnly, includePersonal, personalOnly, group }),
    [collectionId, favoritesOnly, includePersonal, personalOnly, group],
  );
  const searchFilter = useMemo(() => ({ ...listFilter, kind, q }), [kind, listFilter, q]);
  // Both are asked of the server, and their channels come and go with what is on.
  const narrowed = q !== "" || kind !== undefined;
  const lastChannel = useSettingValue<string | null>(SETTING_KEYS.TV_LAST_CHANNEL);
  const dockedChannelId = useDockedChannelId();
  const watchEntry = useWatchEntry();
  const openingChannelId = savedId ?? target?.channelId ?? dockedChannelId ?? lastChannel.value;
  const rowOf = useTVRowOf(listFilter, openingChannelId);
  // Undefined while it is not known yet: the setting is still being read (it
  // says the default meanwhile), or the channel's place is.
  const openRow =
    !savedId && !target && !dockedChannelId && lastChannel.isPending
      ? undefined
      : !openingChannelId
        ? null
        : rowOf.isPending
          ? undefined
          : (rowOf.data ?? null);
  // The list, which follows the view through a search too: the viewer is
  // back where they were when it ends. A search is a list of its own, shown
  // while it is held.
  const listed = useGuideSheet(listFilter, nowMs, spanMs, openRow);
  const found = useGuideSheet(searchFilter, nowMs, spanMs, null, { enabled: narrowed });
  const guide = narrowed ? found : listed;
  // What the lanes show, as the grid last told it; and the same on half
  // hours, for what is drawn from it.
  const viewRef = useRef<GuideSpan | null>(null);
  const [viewSteps, setViewSteps] = useState<GuideSpan | null>(null);
  // Whether now was on screen when the grid last said what it shows.
  const nowInViewRef = useRef(true);
  const nowRef = useRef(nowMs);
  const leadRef = useRef(scale.nowLeadMs);
  useEffect(() => {
    nowRef.current = nowMs;
    leadRef.current = scale.nowLeadMs;
  });
  const { see: seeListed } = listed;
  const { see: seeFound } = found;
  const see = useCallback(
    (view: GuideSpan) => {
      seeListed(view);
      seeFound(view);
    },
    [seeFound, seeListed],
  );
  // The lanes span everything the server keeps.
  const laneSpan = useMemo(
    () => ({ fromMs: guide.frame.minMs, toMs: guide.frame.maxMs }),
    [guide.frame],
  );
  const handleView = useCallback(
    (fromMs: number, toMs: number) => {
      viewRef.current = { fromMs, toMs };
      nowInViewRef.current = nowRef.current >= fromMs && nowRef.current < toMs;
      see({ fromMs, toMs });
      const nowFromMs = nowRef.current - leadRef.current;
      setMode((current) => {
        if (current.kind === "now") {
          // The first word from the grid after it was sent to now.
          if (current.fromMs === null) return { kind: "now", fromMs };
          if (Math.abs(fromMs - current.fromMs) <= FOLLOW_TOLERANCE_MS) return current;
        } else if (current.kind === "jump" && Math.abs(fromMs - current.atMs) <= ARRIVED_MS) {
          return current;
        }
        // Scrolled by hand. Back where Now would put the grid, it follows the
        // clock again; anywhere else it is left where the viewer put it.
        if (Math.abs(fromMs - nowFromMs) <= FOLLOW_TOLERANCE_MS) return { kind: "now", fromMs };
        return current.kind === "free" ? current : { kind: "free" };
      });
      const steps = { fromMs: guideStepStart(fromMs), toMs: guideStepStart(toMs) };
      setViewSteps((current) =>
        current?.fromMs === steps.fromMs && current.toMs === steps.toMs ? current : steps,
      );
    },
    [see],
  );
  /** Sends the grid to `ms` (null is now), and the timeline with it. */
  const goTo = (ms: number | null) => {
    const span = spanMs ?? 0;
    const { minMs, maxMs } = guide.frame;
    const fromMs =
      ms === null ? nowMs - scale.nowLeadMs : Math.min(Math.max(ms, minMs), maxMs - span);
    setMode(ms === null ? { kind: "now", fromMs: null } : { kind: "jump", atMs: fromMs });
    // The timeline is told where the jump goes here, not only by the grid
    // once it has scrolled there: with no grid drawn yet, nothing else says so.
    see({ fromMs, toMs: fromMs + span });
    // And it is where a grid drawn again later opens.
    viewRef.current = { fromMs, toMs: fromMs + span };
    setPosition((current) => ({ ms: ms === null ? null : fromMs, seq: current.seq + 1 }));
    return ms === null ? nowMs : fromMs;
  };
  const { mutate: setFavorite } = useSetTVFavorite();

  // TV channels were turned off under an open guide: the capability says so next.
  const disabled = guide.disabled;
  useEffect(() => {
    if (disabled) onDisabled();
  }, [disabled, onDisabled]);

  const shown = guide.sheet;
  const color = useGuideColorBy(profileId);
  const sheetIndex = useMemo(() => (shown ? indexSheet(shown) : undefined), [shown]);
  const rows = sheetIndex?.rows;
  // What the search found that its rows do not name: a later program, and one
  // on now inside a run of short programs.
  const matches = useMemo<GuideMatch[]>(() => {
    if (!q || !rows) return [];
    return rows.flatMap(({ channel, cells }) => {
      const match = programMatch(channel);
      if (!match || match.endMs <= nowMs) return [];
      // The row names it when that very program has a cell: not in a block,
      // nor while the guide shows another day.
      const program = cells[cellIndexAt(cells, match.startMs)]?.cell.program;
      const named =
        match.startMs <= nowMs && program && Date.parse(program.start_at) === match.startMs;
      return named ? [] : [{ ...match, channel }];
    });
  }, [nowMs, q, rows]);
  /** A row read, by its channel; and the time held for it. */
  const rowOfChannel = useCallback(
    (channelId: string | null | undefined) => {
      const at = channelId && sheetIndex ? sheetIndex.indexOf(channelId) : undefined;
      return at === undefined
        ? undefined
        : { row: sheetIndex!.rowAt(at)!, held: heldOfRow(sheetIndex!, at)! };
    },
    [sheetIndex],
  );
  const [inspectorOpen, setInspectorOpen] = useState(() => readGuideInspector(profileId));
  const [sheetOpen, setSheetOpen] = useState(false);
  // The sheet belongs to the narrow layout. Once there is room for the panel
  // it is closed for good, not kept to come back at the next narrowing.
  const [wasRoomy, setWasRoomy] = useState(roomy);
  if (roomy !== wasRoomy) {
    setWasRoomy(roomy);
    if (roomy) setSheetOpen(false);
  }
  const [picked, setPicked] = useState<PickedCell | null>(null);
  const inspectorRef = useRef<HTMLElement>(null);
  const inspectorToggleRef = useRef<HTMLButtonElement>(null);
  const barDetailsRef = useRef<HTMLButtonElement>(null);
  // Whether focus was last seen inside the panel beside the grid.
  const focusInInspectorRef = useRef(false);
  // What had focus when the details opened gets it back when they close.
  const openerRef = useRef<HTMLElement | null>(null);
  const headingId = useId();
  const inspectorId = useId();
  const fill = useFillViewport<HTMLDivElement>(q ? 252 : short ? 184 : 240);

  // What is on now on the channel this device watched last, else on the first
  // one: the selection until the viewer picks. Kept as last seen for when the
  // time that holds now is not held (the viewer is days away).
  const [lastDefault, setLastDefault] = useState<SelectedCell | null>(null);
  const liveDefault = useMemo<SelectedCell | null>(() => {
    if (!shown || !rows || rows.length === 0) return null;
    const found = rowOfChannel(openingChannelId) ?? rowOfChannel(rows[0]!.channel.id)!;
    if (nowMs < found.held.fromMs || nowMs >= found.held.toMs) return null;
    const cell = found.row.cells[cellIndexAt(found.row.cells, nowMs)];
    return cell ? { row: found.row, cell, summaries: shown.summaries } : null;
  }, [openingChannelId, nowMs, rowOfChannel, rows, shown]);
  if (
    liveDefault &&
    (liveDefault.cell !== lastDefault?.cell || liveDefault.row !== lastDefault.row)
  ) {
    // Kept with its own row's summaries only: the sheet's go with its blocks.
    setLastDefault({
      ...liveDefault,
      summaries: summariesOfRow(liveDefault.row, liveDefault.summaries),
    });
  }

  // The selected cell: the viewer's pick, else what is on now. While the
  // rows scrolled to are read, the pick and the default stay as last seen:
  // the panel does not go and come back.
  const selected = useMemo<SelectedCell | null>(() => {
    if (!shown || shown.total === 0 || !rows) return null;
    if (picked) {
      const found = rowOfChannel(picked.channelId);
      const row = found?.row;
      const cell = row?.cells.find((candidate) => candidate.key === picked.cellKey);
      if (row && cell) return { row, cell, summaries: shown.summaries };
      // A complete list can prove that a filter excluded the station. Show
      // a matching channel at the same time, retaining the original pick
      // for when the viewer clears the filter.
      if (!found && rows.length === shown.total) {
        const first = rows[0]!;
        const at = picked.onAir ? nowMs : picked.atMs;
        const match = first.cells[cellIndexAt(first.cells, at)];
        return match ? { row: first, cell: match, summaries: shown.summaries } : liveDefault;
      }
      // A row or time outside the loaded pages may still be the pick.
      if (
        !found ||
        picked.cell.endMs <= found.held.fromMs ||
        picked.cell.startMs >= found.held.toMs
      ) {
        return { row: picked.row, cell: picked.cell, summaries: picked.summaries };
      }
      // Its time is held and the cell is gone: the schedule changed under
      // the pick, or the setting that folds short programs into blocks did.
      // What the channel shows at the same time takes its place (at now,
      // for a pick that was on air).
      const at = Math.min(
        Math.max(picked.onAir ? nowMs : picked.atMs, found.held.fromMs),
        found.held.toMs - 1,
      );
      const same = found.row.cells[cellIndexAt(found.row.cells, at)];
      if (same) return { row: found.row, cell: same, summaries: shown.summaries };
    }
    return liveDefault ?? lastDefault;
  }, [lastDefault, liveDefault, nowMs, picked, rowOfChannel, rows, shown]);
  // The pick is kept as it is now drawn, so it is right when its time is dropped.
  if (
    picked &&
    selected &&
    selected.cell.key === picked.cellKey &&
    selected.row.channel.id === picked.channelId &&
    (selected.cell !== picked.cell || selected.row !== picked.row)
  ) {
    setPicked({
      ...picked,
      row: selected.row,
      cell: selected.cell,
      summaries: summariesOfRow(selected.row, selected.summaries),
    });
  }
  // A search result or a time jump can point outside the loaded schedule.
  // Pick its cell once the read arrives.
  const [pendingPick, setPendingPick] = useState<{
    channelId: string;
    atMs: number;
    filter?: typeof searchFilter;
  } | null>(null);
  // A time jump should never keep a different filter's inspector waiting.
  if (pendingPick?.filter && pendingPick.filter !== searchFilter) setPendingPick(null);
  // The page clears savedId once the row gets focus. Pick its on-air cell
  // while the id is present so the inspector keeps the same Watch target.
  const requested =
    pendingPick ?? (savedId && !picked ? { channelId: savedId, atMs: nowMs } : null);
  const pendingFound = requested ? rowOfChannel(requested.channelId) : undefined;
  if (
    requested &&
    shown &&
    pendingFound &&
    requested.atMs >= pendingFound.held.fromMs &&
    requested.atMs < pendingFound.held.toMs
  ) {
    const row = pendingFound.row;
    const cell = row.cells[cellIndexAt(row.cells, requested.atMs)];
    if (pendingPick) setPendingPick(null);
    if (row && cell) {
      setPicked({
        channelId: row.channel.id,
        cellKey: cell.key,
        atMs: cell.startMs,
        onAir: cell.startMs <= nowMs && nowMs < cell.endMs,
        row,
        cell,
        summaries: summariesOfRow(row, shown.summaries),
      });
    }
  }
  // One that does not come is given up: its channel may be gone, or its time
  // outside the schedule. The details then show the guide's own choice.
  useEffect(() => {
    if (!pendingPick) return;
    const timer = setTimeout(() => setPendingPick(null), PICK_WAIT_MS);
    return () => clearTimeout(timer);
  }, [pendingPick]);
  const [reveal, setReveal] = useState<{ channelId: string; seq: number } | null>(null);
  /**
   * Shows a program of a channel: the grid goes to its time (to now for one on
   * air) unless that is on screen, its row is brought in view, and its cell is
   * picked once the time is read.
   */
  const showProgram = ({ channelId, atMs }: GuideTarget, onAir: boolean) => {
    const at = onAir ? nowMs : atMs;
    const view = viewRef.current;
    if (!view || at < view.fromMs || at >= view.toMs) goTo(onAir ? null : atMs);
    setReveal((current) => ({ channelId, seq: (current?.seq ?? 0) + 1 }));
    setPendingPick({ channelId, atMs: at });
  };
  // The program the page was opened at, shown once: when the grid's width is
  // known, which says how much time is read.
  const targetKey = target ? `${target.channelId}@${target.atMs}` : null;
  const shownTargetRef = useRef<string | null>(null);
  useEffect(() => {
    if (!target || spanMs === null || shownTargetRef.current === targetKey) return;
    shownTargetRef.current = targetKey;
    showProgram(target, false);
  });
  const selection = useMemo<GuideSelection | null>(
    () => (selected ? { channelId: selected.row.channel.id, cellKey: selected.cell.key } : null),
    [selected],
  );
  // A block names no program. While the selected one is on air, what the
  // channel is playing is asked of On Now.
  const blockOnAir =
    selected !== null &&
    guideCellKind(selected.cell.cell) === "block" &&
    selected.cell.startMs <= nowMs &&
    nowMs < selected.cell.endMs;
  const playing = useTVPlaying(selected?.row.channel.id, { enabled: blockOnAir });
  const playingNow =
    blockOnAir && selected ? playingInBlock(selected.cell, playing.now, nowMs) : undefined;
  const panel = useMemo(() => {
    if (!selected || !shown || pendingPick) return null;
    const base = panelOfCell(selected.row, selected.cell, selected.summaries, nowMs);
    return playingNow
      ? { ...base, playing: { program: playingNow.program, summary: playingNow.summary } }
      : base;
  }, [nowMs, pendingPick, playingNow, selected, shown]);

  const tune = useCallback(
    (channel: TVChannel) => navigate(watchHref(channel), watchEntry),
    [navigate, watchEntry],
  );
  const toggleFavorite = useCallback(
    (channel: TVChannel) =>
      setFavorite(
        { channelId: channel.id, favorite: !channel.favorite },
        { onError: (error) => toast.error(v2ErrorText(error, t("web.tv.favorite.saveFailed"))) },
      ),
    [setFavorite, t],
  );

  // The card keeps what the mouse is over itself: the guide is not drawn again for it.
  const hoverRef = useRef<GuideHoverHandle>(null);
  const handleHover = useCallback((over: GuideHover | null) => hoverRef.current?.over(over), []);
  const liveRow = useCallback((channelId: string) => rowOfChannel(channelId)?.row, [rowOfChannel]);

  const noteOpener = useCallback(() => {
    openerRef.current =
      document.activeElement instanceof HTMLElement && document.activeElement !== document.body
        ? document.activeElement
        : null;
  }, []);
  const setInspector = useCallback(
    (open: boolean) => {
      setInspectorOpen(open);
      rememberGuideInspector(profileId, open);
    },
    [profileId],
  );
  const openDetails = useCallback(() => {
    noteOpener();
    if (roomy) setInspector(true);
    else setSheetOpen(true);
  }, [noteOpener, roomy, setInspector]);
  const selectRef = useRef({ shown, nowMs, roomy, inspectorOpen, openDetails });
  useLayoutEffect(() => {
    selectRef.current = { shown, nowMs, roomy, inspectorOpen, openDetails };
  });
  const handleSelect = useCallback(
    (row: GuideRow, cell: GuideCell, source: "pointer" | "keyboard") => {
      const current = selectRef.current;
      // A choice made in the grid replaces a search match still on its way.
      setPendingPick(null);
      setPicked({
        channelId: row.channel.id,
        cellKey: cell.key,
        atMs: cell.startMs,
        onAir: cell.startMs <= current.nowMs && current.nowMs < cell.endMs,
        row,
        cell,
        summaries: summariesOfRow(row, current.shown?.summaries ?? {}),
      });
      // A click asks for the program: the panel shows it.
      if (source === "pointer" && current.roomy && !current.inspectorOpen) current.openDetails();
    },
    [],
  );
  /**
   * Closes the panel beside the grid. Focus that was inside it goes back to
   * what opened it, or to the grid when that is gone.
   */
  const closeInspector = (
    focusWasInside = inspectorRef.current?.contains(document.activeElement) ?? false,
  ) => {
    setInspector(false);
    if (!focusWasInside) return;
    const opener = openerRef.current?.isConnected ? openerRef.current : null;
    (opener ?? gridTabStop() ?? inspectorToggleRef.current)?.focus({ preventScroll: true });
  };
  const gridTabStop = () =>
    gridWrapRef.current?.querySelector<HTMLElement>(
      '[role="grid"] [data-guide-id][tabindex="0"]',
    ) ?? null;
  // The panel goes when the screen narrows. Focus that was inside it moves to
  // the bar's Details, which stands in for it, instead of falling off the page.
  useEffect(() => {
    if (roomy || !focusInInspectorRef.current) return;
    focusInInspectorRef.current = false;
    (barDetailsRef.current ?? gridTabStop())?.focus({ preventScroll: true });
  }, [roomy]);
  const handleKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.defaultPrevented || !roomy || !inspectorOpen) return;
    // A remote's Back closes the panel; unclaimed, it would leave the page.
    if (!isRemoteBack(event.nativeEvent)) return;
    event.preventDefault();
    closeInspector();
  };

  // The arrows move what is on screen; they stop where the schedule does.
  const atEarliest = viewSteps !== null && viewSteps.fromMs <= guide.frame.minMs;
  const atLatest = viewSteps !== null && viewSteps.toMs >= guide.frame.maxMs;
  // Explicit time navigation also moves the selection, unlike scrolling
  // past a show to compare it with listings farther down the schedule.
  const jumpTo = (ms: number | null) => {
    if (target) onTargetLeft?.();
    const atMs = goTo(ms);
    const row = rowOfChannel(selected?.row.channel.id)?.row ?? rows?.[0];
    setPendingPick(row ? { channelId: row.channel.id, atMs, filter: searchFilter } : null);
    if (row) setReveal((current) => ({ channelId: row.channel.id, seq: (current?.seq ?? 0) + 1 }));
  };
  const shift = (byMs: number) => jumpTo((viewRef.current?.fromMs ?? nowMs) + byMs);
  const jumps = useMemo(
    () =>
      guideJumps(
        nextHourStart(nowMs, timeZone),
        // Two days ahead: the day the clocks go back is 25 hours long.
        midnightsWithin(nowMs, nowMs + 2 * DAY_MS, timeZone)[0],
        nowMs,
      ),
    [nowMs, timeZone],
  );
  const followsNow = mode.kind === "now";
  // The day the guide is on: today while now is on screen (the grid opens a
  // little before now, which just after midnight is still yesterday), after a
  // jump the day of the time jumped to, else the day most of what is on
  // screen is on.
  const nowInView =
    viewSteps === null || viewSteps.toMs <= viewSteps.fromMs
      ? followsNow
      : nowMs >= viewSteps.fromMs && nowMs < viewSteps.toMs + GUIDE_STEP_MS;
  const windowDay = !shown
    ? null
    : formatGuideDay(
        nowInView
          ? nowMs
          : mode.kind === "jump"
            ? mode.atMs
            : viewSteps && viewSteps.toMs > viewSteps.fromMs
              ? (viewSteps.fromMs + viewSteps.toMs) / 2
              : nowMs,
        timeZone,
        wide && !short ? "long" : "short",
      );
  // Left open while it follows now, the guide stays with the clock: when now
  // runs off the right edge (hours later, or after a sleep), the grid goes
  // back to it. A viewer who scrolled away by hand is not moved, also while
  // now is still on screen.
  useEffect(() => {
    const view = viewRef.current;
    if (!followsNow || !view || !nowInViewRef.current || nowMs < view.toMs) return;
    nowInViewRef.current = false;
    setMode({ kind: "now", fromMs: null });
    setPosition((current) => ({ ms: null, seq: current.seq + 1 }));
  }, [followsNow, nowMs]);

  const selectedHeading = panel
    ? panel.program
      ? programHeading(panel.program, panel.summary)
      : panel.blockCount !== undefined
        ? t("web.tv.block.count", { count: panel.blockCount })
        : t("web.tv.cell.unavailable")
    : "";

  const shortHeading = panel?.program
    ? panel.summary?.series_title || panel.summary?.title || panel.program.title
    : selectedHeading;
  const jumpLabel = (jump: (typeof jumps)[number]) =>
    jump.kind === "tomorrow" ? t("web.tv.guide.tomorrow") : formatTime(jump.atMs, { timeZone });
  return (
    <div
      className={cn("flex min-w-0 flex-col", short ? "gap-1" : "gap-3 @max-[19rem]/tv:gap-1.5")}
      onKeyDown={handleKeyDown}
      onFocus={(event) => {
        focusInInspectorRef.current = inspectorRef.current?.contains(event.target) ?? false;
      }}
    >
      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5 @max-[19rem]/tv:gap-1">
        <div
          role="group"
          aria-label={t("web.tv.guide.jumpLabel")}
          className="flex min-w-0 flex-wrap items-center gap-1.5 @max-[35rem]/tv:contents"
        >
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            className="tv-touch shrink-0 rounded-full"
            aria-label={t("web.tv.guide.earlier")}
            title={t("web.tv.guide.earlier")}
            disabled={atEarliest}
            onClick={() => shift(-GUIDE_SHIFT_MS)}
          >
            <ChevronLeft aria-hidden="true" />
          </Button>
          <button
            type="button"
            aria-pressed={followsNow}
            className={chipClass(followsNow)}
            onClick={() => jumpTo(null)}
          >
            {t("web.tv.guide.now")}
          </button>
          {(!wide || short) && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  size="sm"
                  variant="secondary"
                  className="tv-touch rounded-full @max-[19rem]/tv:has-[>svg]:px-1.5"
                  aria-label={t("web.tv.guide.jumpLabel")}
                >
                  <Clock aria-hidden="true" />
                  {mode.kind === "jump" &&
                    !jumps.some(
                      (jump) => jump.kind === "tomorrow" && jump.startMs === mode.atMs,
                    ) && (
                      <span className="tabular-nums @max-[24rem]/tv:sr-only">
                        {formatTime(mode.atMs, { timeZone })}
                      </span>
                    )}
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start">
                {jumps.map((jump) => (
                  <DropdownMenuItem key={jump.startMs} onSelect={() => jumpTo(jump.startMs)}>
                    {jumpLabel(jump)}
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
          {jumps.map((jump) => {
            if ((!wide || short) && jump.kind !== "tomorrow") return null;
            const active = mode.kind === "jump" && mode.atMs === jump.startMs;
            return (
              <button
                key={jump.kind + jump.startMs}
                type="button"
                aria-pressed={active}
                className={cn(chipClass(active), !wide && "@max-[19rem]/tv:hidden")}
                onClick={() => jumpTo(jump.startMs)}
              >
                {jumpLabel(jump)}
              </button>
            );
          })}
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            className="tv-touch shrink-0 rounded-full"
            aria-label={t("web.tv.guide.later")}
            title={t("web.tv.guide.later")}
            disabled={atLatest}
            onClick={() => shift(GUIDE_SHIFT_MS)}
          >
            <ChevronRight aria-hidden="true" />
          </Button>
          {/* When jumping between days the panel and the time grid should agree. */}
          <p
            aria-live="polite"
            className="text-secondary-foreground min-w-0 text-sm @max-[19rem]/tv:grow @max-[19rem]/tv:basis-1/2"
          >
            {windowDay ?? (guide.isPending ? t("web.tv.guide.loading") : null)}
          </p>
        </div>
        <div className="ms-auto flex shrink-0 items-center gap-1.5">
          <GuideDisplayControls
            compact={compact}
            onCompact={(next) => {
              setCompact(next);
              rememberCompactRows(profileId, next);
            }}
            colorBy={color.colorBy}
            onColorBy={color.choose}
          />
          {roomy ? (
            <Button
              ref={inspectorToggleRef}
              type="button"
              variant={inspectorOpen ? "default" : "ghost"}
              size="sm"
              className="rounded-full"
              aria-pressed={inspectorOpen}
              aria-expanded={inspectorOpen}
              aria-controls={inspectorOpen && panel ? inspectorId : undefined}
              onClick={() => {
                if (inspectorOpen) closeInspector(false);
                else openDetails();
              }}
            >
              <PanelRight aria-hidden="true" />
              {t("web.tv.guide.detailsPanel")}
            </Button>
          ) : null}
        </div>
      </div>

      <div
        ref={fill.ref}
        data-testid="guide-workspace"
        data-guide-color={color.colorBy}
        // Later programs of other kinds step back, in the rows kept for what is on now.
        data-guide-only={kind}
        data-fill-viewport=""
        className={cn(
          "flex min-h-0 min-w-0",
          roomy ? "flex-row" : "flex-col",
          short ? "gap-1" : "gap-3 @max-[19rem]/tv:gap-1.5",
        )}
        style={{ height: fill.height ?? undefined }}
      >
        <div ref={gridWrapRef} className="flex min-h-0 min-w-0 flex-1 flex-col gap-2">
          {q && guide.searchPartial && !guide.isError ? (
            <p role="status" className="text-muted-foreground text-sm">
              {t("web.tv.search.checkingPrograms")}
            </p>
          ) : null}
          <GuideMatches
            matches={matches}
            nowMs={nowMs}
            timeZone={timeZone}
            onPick={(match) =>
              showProgram(
                { channelId: match.channel.id, atMs: match.startMs },
                match.startMs <= nowMs,
              )
            }
          />
          {shown && shown.total > 0 ? (
            <GuideGrid
              guide={shown}
              nowMs={nowMs}
              timeZone={timeZone}
              selection={selection}
              onSelect={handleSelect}
              onDetails={openDetails}
              onTune={tune}
              onToggleFavorite={toggleFavorite}
              onHover={handleHover}
              initialChannelId={reveal?.channelId ?? openingChannelId}
              initialRow={openRow ?? null}
              compact={compact}
              short={short}
              position={position}
              revealRow={reveal}
              resumeAt={viewRef}
              followsNow={followsNow}
              onView={handleView}
              onRows={guide.seeRows}
              onScrollDrag={guide.setDragging}
              list={guide.list}
              scrollToRow={guide.moved}
              span={laneSpan}
              failed={guide.failed}
              onRetry={guide.retry}
              busy={guide.isFetching}
              className="min-h-0 flex-1"
            />
          ) : guide.isPending || (guide.searchPartial && !guide.isError) ? (
            <div
              role="status"
              aria-label={t("web.tv.guide.loading")}
              className="border-border bg-card min-h-0 flex-1 space-y-2 overflow-hidden rounded-2xl border p-3"
            >
              {Array.from({ length: 10 }, (_, index) => (
                <Skeleton key={index} className="h-12 w-full rounded-lg" />
              ))}
            </div>
          ) : guide.isError && !disabled ? (
            <GuideError
              error={guide.error}
              fallback={t("web.tv.guide.loadFailed")}
              onRetry={guide.retry}
              onClearSearch={q ? onClearSearch : undefined}
            />
          ) : (
            <GuideEmpty
              filter={filter}
              onAllGroups={onAllGroups}
              onAllKinds={onAllKinds}
              onClearSearch={onClearSearch}
            />
          )}
        </div>

        {roomy && inspectorOpen && panel ? (
          <aside
            ref={inspectorRef}
            id={inspectorId}
            aria-labelledby={headingId}
            className="border-border bg-card w-[348px] shrink-0 overflow-y-auto overscroll-contain rounded-2xl border"
          >
            <ProgramPanel
              panel={panel}
              nowMs={nowMs}
              timeZone={timeZone}
              onToggleFavorite={toggleFavorite}
              headingId={headingId}
              close={
                <button
                  type="button"
                  className={OVER_ARTWORK_BUTTON}
                  aria-label={t("web.tv.guide.closeDetails")}
                  title={t("web.tv.guide.closeDetails")}
                  // The button goes with the panel, so focus always moves on.
                  onClick={() => closeInspector(true)}
                >
                  <X aria-hidden="true" className="size-4" />
                </button>
              }
              footer={
                <p className="text-muted-foreground border-border border-t pt-3 text-xs leading-relaxed">
                  {t("web.tv.guide.keyboardHint")}
                </p>
              }
            />
          </aside>
        ) : null}

        {!roomy && panel ? (
          <section
            aria-label={t("web.tv.guide.selected")}
            data-channel-color={knownChannelColor(panel.channel.color)}
            className={cn(
              "border-border bg-card flex shrink-0 items-center gap-2 rounded-2xl border sm:gap-3",
              short ? "px-2 py-1" : "p-2.5 @max-[19rem]/tv:p-1.5 @max-[14rem]/tv:gap-1",
            )}
          >
            <ChannelBadge channel={panel.channel} size="md" className="@max-[17rem]/tv:hidden" />
            <div className="min-w-0 flex-1">
              {/* The channel keeps its place; the times give way first, and at
                  phone width they are left to the grid and the sheet. */}
              <p className="text-muted-foreground flex min-w-0 text-xs">
                <span
                  dir="auto"
                  className="max-w-full shrink-0 truncate font-semibold sm:max-w-[65%]"
                >
                  {channelName(panel.channel)}
                </span>
                {(panel.program || panel.blockCount !== undefined) && (
                  <span className="min-w-0 truncate tabular-nums max-sm:hidden">
                    {SEPARATOR}
                    {t("web.tv.cell.timeRange", clockTimes(panel.startMs, panel.endMs, timeZone))}
                  </span>
                )}
              </p>
              <p
                dir="auto"
                className={cn(
                  "text-sm leading-tight font-semibold",
                  short ? "truncate" : "line-clamp-2 @max-[19rem]/tv:line-clamp-1",
                )}
                title={selectedHeading}
              >
                {wide ? selectedHeading : shortHeading}
              </p>
            </div>
            <Button
              asChild
              size="sm"
              className="rounded-full max-sm:size-10 max-sm:p-0 @max-[17rem]/tv:max-h-[44px] @max-[17rem]/tv:max-w-[44px]"
            >
              <Link
                to={watchHref(panel.channel)}
                {...watchEntry}
                aria-label={t("web.tv.channel.watch", { channel: channelName(panel.channel) })}
              >
                {panel.program || panel.blockCount !== undefined ? (
                  <Play className="fill-current" aria-hidden="true" />
                ) : (
                  <Clock aria-hidden="true" />
                )}
                <span className="max-sm:sr-only">
                  {panel.onNow && (panel.program || panel.blockCount !== undefined)
                    ? t("web.tv.detail.watch")
                    : t(
                        panel.program || panel.blockCount !== undefined
                          ? "web.tv.detail.watchNow"
                          : "web.tv.detail.watchChannel",
                      )}
                </span>
              </Link>
            </Button>
            <Button
              type="button"
              variant="secondary"
              ref={barDetailsRef}
              size="sm"
              className="rounded-full max-sm:size-10 max-sm:p-0 @max-[17rem]/tv:max-h-[44px] @max-[17rem]/tv:max-w-[44px]"
              aria-label={t("web.tv.onNow.detailsOf", { title: selectedHeading })}
              onClick={openDetails}
            >
              <Info aria-hidden="true" />
              <span className="max-sm:sr-only">{t("web.tv.onNow.details")}</span>
            </Button>
          </section>
        ) : null}
      </div>

      <GuideHoverCard
        ref={hoverRef}
        rowOf={liveRow}
        nowMs={nowMs}
        timeZone={timeZone}
        onToggleFavorite={toggleFavorite}
      />
      <ProgramSheet
        panel={!roomy && sheetOpen ? panel : null}
        onClose={() => setSheetOpen(false)}
        // What opened the sheet can be gone when it closes (the bar goes when
        // the screen widens): the grid's tab stop then.
        returnFocusTo={() => (openerRef.current?.isConnected ? openerRef.current : gridTabStop())}
        nowMs={nowMs}
        timeZone={timeZone}
        onToggleFavorite={toggleFavorite}
      />
    </div>
  );
}
