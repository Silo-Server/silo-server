import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
} from "react";
import { defaultRangeExtractor, useVirtualizer, type Range } from "@tanstack/react-virtual";
import { ListFilter, Search, Star, X } from "lucide-react";
import "@/styles/player-hud.css";
import "@/styles/live-tv.css";
import type { TVOnNowItem } from "@/api/v2/tv";
import { searchRefreshMs, useLineupKey } from "@/hooks/queries/tv";
import { LIST_PAGE, useTVListWindow, type ListWindowRequest } from "@/hooks/queries/tvListWindow";
import { useDebounce } from "@/hooks/useDebounce";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { ON_NOW_IDLE_REFRESH_MS, useRefreshAt } from "@/hooks/useRefreshAt";
import { useServerNow } from "@/hooks/useServerNow";
import { useTVTimeZone } from "@/hooks/useTVTimeZone";
import { useAppLanguage, useT, type MessageKey } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { ALL_GROUP, FAVORITES_GROUP, numberColumnChars } from "@/lib/tv/channelGroups";
import { rememberListByGroup } from "@/lib/tv/guideView";
import { nextOnNowChangeMs } from "@/lib/tv/onNow";
import { isSearchRefused, SEARCH_MAX_CHARS } from "@/lib/tv/search";
import { upcomingMatch, type GuideTarget } from "@/lib/tv/upcomingMatch";
import { cn } from "@/lib/utils";
import { PlayerModalDialog } from "@/player/components/PlayerModalDialog";
import { useChannelTrayGroups, SOURCE, COLLECTION } from "./useChannelTrayGroups";
import { ChannelTrayEmpty } from "./ChannelTrayEmpty";
import { TrayRow } from "./ChannelTrayRow";
import { GroupPicker } from "./GroupPicker";

/** A row's height in rem: two lines of text beside a logo, and a finger's reach. */
const ROW_REM = 4;
/** Typed digits stay one number for this long after the last. */
const NUMBER_ENTRY_MS = 1_500;
/** The list goes to a typed number, and a search is made, after this pause in typing. */
const TYPING_PAUSE_MS = 250;
/** More rows are read when the rows drawn come this close to an end of the rows held. */
const NEAR_END_ROWS = 12;
/** Where the groups stand beside the list rather than above it. */
const WIDE = "(min-width: 75rem)";
const PICKER = "groups";
/** What the server takes as a channel number: 5, 5.1, 5-2. */
const CHANNEL_NUMBER = /^\d+(?:[.-]\d+)?$/;

interface ChannelTrayProps {
  /** The tuned channel: marked, in view and focused when the list opens. */
  currentId: string;
  /** Digits typed while watching: the list opens in number entry, on that number. */
  initialNumber?: string;
  onClose: () => void;
  onPick: (channelId: string) => void;
  /** Opens the guide at a program that starts later, which a search found. */
  onShowInGuide: (target: GuideTarget) => void;
}

/** A place the list was sent to, in the list named: a number, an end, or the rows around a channel read again. */
interface Jump {
  listKey: string;
  around?: string;
  fromNumber?: string;
  /** A place in the list, from 0: its start, or the start of its last page. */
  offset?: number;
  /** Which row takes the tab stop once the rows are in, when no channel is named. */
  land: "first" | "last";
  seq: number;
}

function rootRem(): number {
  if (typeof window === "undefined") return 16;
  return Number.parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
}

/**
 * The lineup as a list beside the picture, to pick a channel from: every
 * channel with its number, logo and name, what it shows now and how long is
 * left of it, narrowed by a group (favorites, a collection, or one of a
 * source's own groups) or a search.
 *
 * It holds a lineup of any length, because it never holds the lineup. It
 * opens with one page of channels around the playing one, each with its
 * program, and reads a page more either way as the viewer scrolls; the pages
 * furthest behind are let go. The server finds the place, makes the search,
 * goes to a typed number and counts, so opening the list, a keystroke and a
 * scroll each cost a request or none, for 100 channels as for 200,000.
 *
 * A source's groups can run to thousands, so they are not listed here: one
 * "Groups" entry opens the picker in the list's place, and the group chosen
 * stands as one entry of its own.
 *
 * A search, and a channel number typed, look in the whole lineup whichever
 * group is chosen: a viewer who types "205" or a channel's name means that
 * channel, not "that channel if it is in this group". A search finds
 * channels by name, call sign and number, as the server reads them (accents
 * aside; a number matches from its start), then by the title of what they
 * have on air, then by a program of the next 24 hours: such a row says when
 * that is, and opens the guide there. A typed number puts the list on All, at that number or the next
 * one after it.
 *
 * The list is one tab stop; the arrows, Page Up and Down, Home and End move
 * along it, as a remote's would. It is a modal dialog in the top layer: it
 * keeps focus inside, closes on Escape wherever focus is, returns focus to
 * the button that opened it, and stays above a fullscreen player. The opener
 * must hold focus when this mounts.
 */
export function ChannelTray({
  currentId,
  initialNumber,
  onClose,
  onPick,
  onShowInGuide,
}: ChannelTrayProps) {
  const t = useT();
  useAppLanguage();
  const nowMs = useServerNow();
  const { timeZone } = useTVTimeZone();
  /** The channel, or the guide at the later program it was found by. */
  const pick = ({ channel }: TVOnNowItem) => {
    const match = upcomingMatch(channel, nowMs);
    if (match) onShowInGuide({ channelId: channel.id, atMs: match.startMs });
    else onPick(channel.id);
  };
  const wide = useMediaQuery(WIDE);
  const { profileId, sourceGroups, group, groups, setPicked, sourceName, ready } =
    useChannelTrayGroups(currentId, initialNumber);
  const hasSourceGroups = (sourceGroups.data?.length ?? 0) > 0;
  const [picking, setPicking] = useState(false);
  const [search, setSearch] = useState("");
  // A search is made after a pause in typing; the rows of the last list stay until it answers.
  const q = useDebounce(search.trim(), TYPING_PAUSE_MS);
  const searching = search.trim() !== "";
  // Which list the rows are of: a search of the whole lineup, or the group chosen.
  const listKey = q ? `q:${q}` : group.key;
  const request = useMemo<ListWindowRequest>(() => {
    if (q) return { q };
    if (group.kind === "favorites") return { favoritesOnly: true };
    if (group.kind === "collection") return { collectionId: group.key.slice(COLLECTION.length) };
    if (group.kind === "source") return { group: group.name };
    return {};
  }, [group, q]);

  // Where the list was sent since it opened: by a typed number, Home or End,
  // or to the rows it shows read again. Opened by digits typed while
  // watching, it starts at that number.
  const seq = useRef(1);
  const [jump, setJump] = useState<Jump | null>(() =>
    initialNumber && CHANNEL_NUMBER.test(initialNumber)
      ? { listKey: ALL_GROUP, fromNumber: initialNumber, land: "first", seq: 1 }
      : null,
  );
  // A list not sent anywhere opens around the playing channel; a search at its best match.
  const opening = useMemo<Omit<Jump, "listKey">>(
    () =>
      jump && jump.listKey === listKey
        ? jump
        : { around: q ? undefined : currentId, land: "first", seq: 0 },
    [currentId, jump, listKey, q],
  );
  const list = useTVListWindow(request, opening, {
    // Not before the playing channel's group is known, where the list opens on it.
    enabled: ready,
  });
  const rows = useMemo(() => list.items ?? [], [list.items]);
  const indexById = useMemo(
    () => new Map(rows.map((entry, index) => [entry.channel.id, index])),
    [rows],
  );
  const numberChars = useMemo(
    () => numberColumnChars(rows.map((entry) => entry.channel.number)),
    [rows],
  );
  // The rows shown are the ones asked for: not those of the list before, kept while this one is read.
  const arrived = list.items !== undefined && !list.stale;
  const windowKey = `${listKey}#${opening.seq}`;

  // The row that holds the list's one tab stop: the one the viewer moved to,
  // else where the list was opened, else the playing channel.
  const [activeId, setActiveId] = useState<string | null>(null);
  const landIndex = opening.land === "last" ? rows.length - 1 : 0;
  const openedIndex = opening.around ? indexById.get(opening.around) : landIndex;
  const activeIndex = Math.max(
    0,
    (activeId === null ? undefined : indexById.get(activeId)) ??
      openedIndex ??
      indexById.get(currentId) ??
      0,
  );

  const scrollRef = useRef<HTMLDivElement | null>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const groupsRef = useRef<HTMLDivElement>(null);
  const [rowPx] = useState(() => ROW_REM * rootRem());
  const virtualizer = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => rowPx,
    overscan: 6,
    // The row with the tab stop stays drawn wherever the list is scrolled,
    // so focus always has somewhere to be.
    rangeExtractor: useCallback(
      (range: Range) => {
        const indexes = defaultRangeExtractor(range);
        if (activeIndex < rows.length && !indexes.includes(activeIndex)) {
          indexes.push(activeIndex);
          indexes.sort((a, b) => a - b);
        }
        return indexes;
      },
      [activeIndex, rows.length],
    ),
  });
  const drawn = virtualizer.getVirtualItems();

  const [listHeight, setListHeight] = useState(0);
  const [scrollBox, setScrollBox] = useState<HTMLDivElement | null>(null);
  const scrollBoxRef = useCallback((element: HTMLDivElement | null) => {
    scrollRef.current = element;
    setScrollBox(element);
  }, []);
  useEffect(() => {
    if (!scrollBox || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() => setListHeight(scrollBox.clientHeight));
    observer.observe(scrollBox);
    return () => observer.disconnect();
  }, [scrollBox]);

  const [focusRequest, setFocusRequest] = useState(0);
  // The list whose rows have been put where they were opened.
  const [placedKey, setPlacedKey] = useState<string | null>(null);
  const focusRow = (index: number) =>
    scrollRef.current
      ?.querySelector<HTMLElement>(`[data-index="${index}"] [data-channel]`)
      ?.focus({ preventScroll: true });
  // What the rows on their way are to do once they are in: take focus, and
  // stand where the rows they replace stood (a row's id and how far down the
  // view it was).
  const onArrival = useRef<{ focus: boolean; keep?: { id: string; top: number } }>({
    focus: false,
  });
  const lastArrived = useRef<string | null>(null);
  const held = useRef<readonly TVOnNowItem[]>([]);
  useLayoutEffect(() => {
    const box = scrollRef.current;
    // Read here too: a box already laid out when it mounts is not resized.
    const height = listHeight || box?.clientHeight || 0;
    if (!box || !arrived || rows.length === 0 || height === 0) return;
    if (lastArrived.current !== windowKey) {
      // Another list, or this one opened somewhere else: the rows are put where they were asked for.
      const first = lastArrived.current === null;
      lastArrived.current = windowKey;
      setPlacedKey(windowKey);
      held.current = rows;
      const { focus, keep } = onArrival.current;
      onArrival.current = { focus: false };
      const kept = keep ? indexById.get(keep.id) : undefined;
      if (kept !== undefined) virtualizer.scrollToOffset(Math.max(0, kept * rowPx - keep!.top));
      else
        virtualizer.scrollToIndex(openedIndex ?? activeIndex, {
          align: opening.fromNumber && opening.land === "first" ? "start" : "center",
        });
      // The list opens focused on its row, unless a search is being typed.
      // Asked for, not done here: the row is drawn after the scroll.
      if (focus || (first && document.activeElement !== searchRef.current))
        setFocusRequest((count) => count + 1);
      return;
    }
    // The same list with a page more: rows added before the ones held push
    // them down, so the view is moved by as much and nothing jumps.
    const before = held.current;
    held.current = rows;
    if (before === rows || before.length === 0) return;
    const firstNow = indexById.get(before[0]!.channel.id);
    const shift =
      firstNow ?? -before.findIndex((entry) => entry.channel.id === rows[0]!.channel.id);
    if (shift && Number.isFinite(shift)) virtualizer.scrollToOffset(box.scrollTop + shift * rowPx);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- when the rows, their list or the box's height change
  }, [arrived, listHeight, rows, windowKey]);

  /** The row in the middle of the view, to read the rows around again, and where it stands. */
  const middleRow = () => {
    const box = scrollRef.current;
    const index = Math.min(
      rows.length - 1,
      Math.floor(((box?.scrollTop ?? 0) + (box?.clientHeight ?? 0) / 2) / rowPx),
    );
    const id = rows[index]?.channel.id;
    return id === undefined ? undefined : { id, top: index * rowPx - (box?.scrollTop ?? 0) };
  };
  const focusInList = () => scrollRef.current?.contains(document.activeElement) ?? false;
  /** Reads the rows in view again, where they are: programs have ended, or the list changed under them. */
  const reopen = useCallback(() => {
    const keep = middleRow();
    if (!keep) return;
    onArrival.current = { focus: focusInList(), keep };
    setJump({ listKey, around: keep.id, land: "first", seq: ++seq.current });
    // eslint-disable-next-line react-hooks/exhaustive-deps -- reads the view as it is when called
  }, [listKey, rows]);

  // A page more as the rows drawn come near an end of the rows held. A cursor
  // the server no longer takes (minutes old, or the lineup changed) means the
  // rows held are out of date: the ones in view are read again.
  const firstDrawn = drawn[0]?.index ?? 0;
  const lastDrawn = drawn.at(-1)?.index ?? 0;
  const { more, hasNext, hasPrevious, isFetching, nextFailed, previousFailed } = list;
  // Not before the rows stand where they were opened: until then the view is at their top.
  const canReadMore = arrived && placedKey === windowKey && !isFetching;
  const restarted = useRef<string | null>(null);
  const readMore = useCallback(
    async (direction: "next" | "previous", manual = false) => {
      const refused = await more(direction);
      if (lastArrived.current !== windowKey) return;
      // A short page may still be at the edge after reopening. A second
      // refusal in a row then waits for the viewer, just like a network error.
      if (!refused) restarted.current = null;
      else if (manual || restarted.current !== listKey) {
        restarted.current = listKey;
        reopen();
      }
    },
    [listKey, more, reopen, windowKey],
  );
  // The lineup moved (an event said so, or a read found it): the rows held
  // are of the lineup before, a late page of it too. The rows in view are
  // read again where they stand; with none held (a list with no rows, or its
  // first page on its way), the list is read again where it was opened. A
  // hidden tab reads it when it is back.
  const lineupKey = useLineupKey();
  const lineupSeenRef = useRef(lineupKey);
  const lineupOwedRef = useRef(false);
  const readForLineup = useRef(() => {});
  useEffect(() => {
    readForLineup.current = () => {
      lineupOwedRef.current = false;
      // Rows of this list: read again where they stand. None, or only the
      // rows of the list before while this one is on its way: where it was opened.
      if (rows.length > 0 && arrived) reopen();
      else setJump({ ...opening, listKey, seq: ++seq.current });
    };
  });
  useEffect(() => {
    if (lineupSeenRef.current === lineupKey) return;
    lineupSeenRef.current = lineupKey;
    lineupOwedRef.current = true;
    if (document.visibilityState !== "hidden") readForLineup.current();
  }, [lineupKey]);
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState !== "hidden" && lineupOwedRef.current) {
        readForLineup.current();
      }
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, []);
  useEffect(() => {
    const box = scrollRef.current;
    if (!canReadMore || !box) return;
    // By where the view is now, which the rows drawn follow a moment later.
    const firstSeen = Math.floor(box.scrollTop / rowPx);
    const lastSeen = Math.ceil((box.scrollTop + box.clientHeight) / rowPx);
    const direction =
      hasNext && !nextFailed && lastSeen >= rows.length - NEAR_END_ROWS
        ? "next"
        : hasPrevious && !previousFailed && firstSeen < NEAR_END_ROWS
          ? "previous"
          : null;
    if (!direction) return;
    void readMore(direction);
  }, [
    canReadMore,
    firstDrawn,
    hasNext,
    hasPrevious,
    lastDrawn,
    readMore,
    nextFailed,
    previousFailed,
    rowPx,
    rows.length,
  ]);

  // What the rows drawn show is read again when the first program among them ends.
  const changeMs = useMemo(
    () => nextOnNowChangeMs(drawn.flatMap((item) => rows[item.index] ?? [])),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- the rows drawn, by their range
    [firstDrawn, lastDrawn, rows],
  );
  useRefreshAt(q ? null : changeMs, () => readForLineup.current(), {
    enabled: arrived && !nextFailed && !previousFailed && !isFetching,
    idleMs: q ? searchRefreshMs(list.searchPartial) : ON_NOW_IDLE_REFRESH_MS,
  });

  // Focus follows a move made from the keyboard, once its row is drawn. Each
  // request is its own, so a move to the row that already has the tab stop
  // (back from the groups or the search) still takes focus there.
  useEffect(() => {
    if (focusRequest !== 0) focusRow(activeIndex);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- only on a new request
  }, [focusRequest]);
  const moveTo = (index: number) => {
    const next = Math.max(0, Math.min(rows.length - 1, index));
    const target = rows[next];
    if (!target) return;
    setActiveId(target.channel.id);
    setFocusRequest((count) => count + 1);
    virtualizer.scrollToIndex(next, { align: "auto" });
  };
  /** Sends the list somewhere its rows held do not reach; focus follows when it was in the list. */
  const jumpTo = (place: Pick<Jump, "listKey" | "fromNumber" | "offset" | "land">) => {
    onArrival.current = { focus: focusInList() };
    // The row with focus is about to go: the list itself holds it meanwhile.
    if (focusInList()) scrollRef.current?.focus({ preventScroll: true });
    setActiveId(null);
    setJump({ ...place, seq: ++seq.current });
  };

  // Digits typed in the list: one number until a pause. The list goes to it
  // after a shorter pause, so a number typed in one go is one request.
  const [typedNumber, setTypedNumber] = useState(initialNumber ?? "");
  useEffect(() => {
    if (!typedNumber) return;
    const timer = setTimeout(() => setTypedNumber(""), NUMBER_ENTRY_MS);
    return () => clearTimeout(timer);
  }, [typedNumber]);
  const numberTimer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(numberTimer.current), []);
  /** A number typed: the whole lineup, at that number or the next after it. "" lets go of one half typed. */
  const goToNumber = (typed: string) => {
    setTypedNumber(typed);
    clearTimeout(numberTimer.current);
    // "12." is a number half typed: the list waits for the rest.
    if (!CHANNEL_NUMBER.test(typed)) return;
    numberTimer.current = setTimeout(() => {
      setPicked(ALL_GROUP);
      setSearch("");
      jumpTo({ listKey: ALL_GROUP, fromNumber: typed, land: "first" });
    }, TYPING_PAUSE_MS);
  };

  const pageRows = () =>
    Math.max(1, Math.floor((scrollRef.current?.clientHeight || 8 * rowPx) / rowPx) - 1);
  const handleListKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.altKey || event.ctrlKey || event.metaKey) return;
    const rtl = getComputedStyle(event.currentTarget).direction === "rtl";
    const key = event.key;
    let handled = true;
    if (key === "ArrowDown") moveTo(activeIndex + 1);
    else if (key === "ArrowUp") moveTo(activeIndex - 1);
    else if (key === "PageDown") moveTo(activeIndex + pageRows());
    else if (key === "PageUp") moveTo(activeIndex - pageRows());
    else if (key === "Home") {
      // The ends of the list shown, whichever it is, by their place in it:
      // a channel's number says nothing of where a list ends.
      if (list.hasPrevious) jumpTo({ listKey, offset: 0, land: "first" });
      else moveTo(0);
    } else if (key === "End") {
      if (list.hasNext)
        jumpTo({ listKey, offset: Math.max(0, list.total - LIST_PAGE), land: "last" });
      else moveTo(rows.length - 1);
    } else if (wide && key === (rtl ? "ArrowRight" : "ArrowLeft")) focusGroup(group.key);
    else if (/^[0-9.-]$/.test(key)) goToNumber((typedNumber + key).slice(-8));
    else if (key === "Backspace" && typedNumber) goToNumber(typedNumber.slice(0, -1));
    else if (key.length === 1 && key !== " " && !event.nativeEvent.isComposing) {
      // A letter starts a search with it and the digits before it: "3sat" is a name, not channel 3.
      setSearch((before) => before + typedNumber + key);
      goToNumber("");
      searchRef.current?.focus();
    } else handled = false;
    if (handled) event.preventDefault();
  };

  const focusGroup = (key: string) =>
    groupsRef.current?.querySelector<HTMLElement>(`[data-group="${CSS.escape(key)}"]`)?.focus();
  // Where focus goes once the picker has closed: a key of the groups, or nowhere.
  const focusAfterPicker = useRef<string | null>(null);
  const closePicker = (focusKey: string | null) => {
    focusAfterPicker.current = focusKey;
    setPicking(false);
  };
  const chooseGroup = (key: string) => {
    setPicked(key);
    // Picked in the picker: focus goes to the group's own entry.
    if (picking) closePicker(key);
    // How the viewer browses is kept, for where the list opens next time.
    rememberListByGroup(profileId, key.startsWith(SOURCE));
    // The list starts again on the playing channel, where the group holds it.
    setActiveId(null);
    setJump(null);
    goToNumber("");
  };
  // The picker closed from inside it: by a pick, to that group; by Escape, to
  // the entry that opened it. Closed by typing a search, focus stays there.
  useEffect(() => {
    if (picking) return;
    const key = focusAfterPicker.current;
    focusAfterPicker.current = null;
    if (key) focusGroup(key);
  }, [picking]);
  const handleGroupKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    // The entries the arrows move along: each group, then the way to the rest.
    const keys = groups.map((candidate) => candidate.key);
    if (hasSourceGroups) keys.push(PICKER);
    const at = (event.target as HTMLElement).closest<HTMLElement>("[data-group]")?.dataset.group;
    const index = keys.indexOf(at ?? group.key);
    const rtl = getComputedStyle(event.currentTarget).direction === "rtl";
    const forward = wide ? "ArrowDown" : rtl ? "ArrowLeft" : "ArrowRight";
    const back = wide ? "ArrowUp" : rtl ? "ArrowRight" : "ArrowLeft";
    const toList = wide ? (rtl ? "ArrowLeft" : "ArrowRight") : "ArrowDown";
    let next: string | undefined;
    if (event.key === forward) next = keys[index + 1];
    else if (event.key === back) next = keys[index - 1];
    else if (event.key === "Home") next = keys[0];
    else if (event.key === "End") next = keys.at(-1);
    else if (event.key === toList && !picking) {
      event.preventDefault();
      moveTo(activeIndex);
      return;
    } else return;
    event.preventDefault();
    if (!next) return;
    // The way to the rest is only moved to: a press opens it.
    if (next !== PICKER) chooseGroup(next);
    focusGroup(next);
  };

  // Nothing to show: still being read, could not be read, or the list is empty.
  const refused = q !== "" && isSearchRefused(list.error);
  const emptyText: MessageKey = !arrived
    ? refused
      ? "web.tv.search.refused.title"
      : list.isError
        ? "web.tv.onNow.loadFailed"
        : "web.ui.loading"
    : searching
      ? "web.tv.search.empty.title"
      : group.kind === "source"
        ? "web.tv.groups.empty.title"
        : group.kind === "favorites"
          ? "web.tv.guide.emptyFavorites.title"
          : "web.tv.guide.emptyCollection.title";
  const pageFailure = (direction: "previous" | "next") => (
    <div role="alert" className="flex shrink-0 items-center justify-center gap-2 px-3 py-1 text-sm">
      {direction === "previous"
        ? t("web.tv.player.previousChannelsFailed")
        : t("web.tv.player.nextChannelsFailed")}
      <button
        type="button"
        disabled={isFetching}
        className="shrink-0 rounded-lg bg-[var(--hud-hover)] px-3 py-2 font-semibold"
        onClick={() => void readMore(direction, true)}
      >
        {t("common.tryAgain")}
      </button>
    </div>
  );
  const chipClass = (active: boolean) =>
    cn(
      // A name can be 200 characters: in the row above the list it is cut short.
      "inline-flex max-w-44 shrink-0 items-center gap-1.5 rounded-full px-2.5 py-1.5 text-[0.8125rem] font-semibold outline-none focus-visible:ring-2 focus-visible:ring-inset min-[75rem]:max-w-none",
      "min-[75rem]:w-full min-[75rem]:justify-between min-[75rem]:rounded-lg min-[75rem]:px-3 min-[75rem]:py-2 min-[75rem]:text-start",
      active
        ? "bg-[var(--hud-paper)] text-[var(--hud-ink)] focus-visible:ring-[var(--hud-ink)] focus-visible:ring-offset-2 focus-visible:ring-offset-[var(--hud-paper)]"
        : "bg-[var(--hud-hover)] text-[var(--hud-ash)] hover:text-[var(--hud-paper)] focus-visible:ring-[var(--hud-paper)] min-[75rem]:bg-transparent min-[75rem]:hover:bg-[var(--hud-hover)]",
    );

  return (
    <PlayerModalDialog
      label={t("web.tv.player.channels")}
      onClose={onClose}
      className={cn(
        "hud m-0 max-h-none max-w-none overflow-hidden border-[var(--hud-hairline)] bg-[var(--hud-panel)] p-0 text-[var(--hud-paper)] backdrop:bg-black/40",
        "tv-channel-tray",
      )}
    >
      <div
        className="flex h-full min-h-0 flex-col pt-[max(0.75rem,env(safe-area-inset-top))] pb-[max(0.5rem,env(safe-area-inset-bottom))]"
        onKeyDown={(event) => {
          // Escape leaves the picker, wherever in the list focus is, and not
          // the whole list; focus goes back to the entry that opened it.
          if (!picking || event.key !== "Escape") return;
          event.preventDefault();
          event.stopPropagation();
          closePicker(PICKER);
        }}
      >
        <div className="flex items-center gap-2 px-4 pb-3 sm:px-5">
          <h2 className="min-w-0 flex-1 truncate text-base font-semibold">
            {t("web.tv.player.channels")}
          </h2>
          {typedNumber ? (
            <div
              data-testid="tray-number"
              aria-live="polite"
              dir="ltr"
              className="shrink-0 rounded-lg bg-[var(--hud-hover)] px-3 py-1 text-lg font-semibold tabular-nums"
            >
              {typedNumber}
            </div>
          ) : null}
          <button
            type="button"
            className="hud-icon-btn shrink-0"
            aria-label={t("web.ui.close")}
            title={t("web.ui.close")}
            onClick={onClose}
          >
            <X aria-hidden="true" />
          </button>
        </div>
        <div className="px-4 pb-3 sm:px-5">
          <div className="flex h-10 min-w-0 items-center gap-2 rounded-full border border-[var(--hud-hairline)] bg-[var(--hud-hover)] px-3.5 focus-within:border-[var(--hud-paper)]">
            <Search aria-hidden="true" className="size-4 shrink-0 text-[var(--hud-ash)]" />
            <input
              ref={searchRef}
              type="search"
              maxLength={SEARCH_MAX_CHARS}
              value={search}
              onChange={(event) => {
                setSearch(event.target.value);
                goToNumber("");
                setActiveId(null);
                setPicking(false);
              }}
              onKeyDown={(event) => {
                // Enter that confirms a candidate of an input method is not a pick.
                if (event.nativeEvent.isComposing) return;
                // The best match of the search typed, once it has answered.
                if (event.key === "Enter" && arrived && q === search.trim() && rows[0]) {
                  event.preventDefault();
                  pick(rows[0]);
                } else if (event.key === "ArrowDown" && rows.length > 0) {
                  event.preventDefault();
                  moveTo(activeIndex);
                }
              }}
              aria-label={t("web.tv.player.find.label")}
              placeholder={t("web.tv.player.find.placeholder")}
              // The pill around it shows the focus.
              className="min-w-0 flex-1 bg-transparent text-base outline-none placeholder:text-[var(--hud-ash)] focus-visible:shadow-none min-[75rem]:text-sm"
            />
          </div>
        </div>

        <div className="flex min-h-0 flex-1 flex-col min-[75rem]:flex-row">
          <div
            ref={groupsRef}
            role="group"
            aria-label={t("web.tv.guide.filterLabel")}
            onKeyDown={handleGroupKeyDown}
            className={cn(
              "hud-panel-scroll flex shrink-0 items-start gap-1.5 px-3 pb-2 sm:px-4",
              "min-[75rem]:w-52 min-[75rem]:flex-col min-[75rem]:gap-0.5 min-[75rem]:border-e min-[75rem]:border-[var(--hud-hairline)] min-[75rem]:px-2 min-[75rem]:pb-2",
            )}
          >
            <div className="tv-tray-scopes hud-panel-scroll">
              {groups.map((candidate) => {
                const active = candidate.key === group.key;
                return (
                  <button
                    key={candidate.key}
                    type="button"
                    data-group={candidate.key}
                    title={candidate.name}
                    aria-pressed={active && !searching}
                    tabIndex={active ? 0 : -1}
                    onClick={() => chooseGroup(candidate.key)}
                    className={chipClass(active && !searching)}
                  >
                    <span className="flex min-w-0 items-center gap-1.5">
                      {candidate.key === FAVORITES_GROUP ? (
                        <Star aria-hidden="true" className="size-3.5 shrink-0" />
                      ) : null}
                      <span dir="auto" className="truncate">
                        {candidate.name}
                      </span>
                    </span>
                    <span className="shrink-0 text-xs font-medium tabular-nums">
                      {candidate.count === undefined ? null : formatCount(candidate.count)}
                    </span>
                  </button>
                );
              })}
            </div>
            {hasSourceGroups ? (
              <button
                type="button"
                data-group={PICKER}
                aria-haspopup="listbox"
                aria-expanded={picking}
                tabIndex={0}
                onClick={() => setPicking((open) => !open)}
                className={cn(chipClass(false), "max-[75rem]:max-w-[43%]")}
              >
                <span className="flex min-w-0 items-center gap-1.5">
                  <ListFilter aria-hidden="true" className="size-3.5 shrink-0" />
                  <span className="truncate">{t("web.tv.groups.title")}</span>
                </span>
                <span className="shrink-0 text-xs font-medium tabular-nums">
                  {formatCount(sourceGroups.data?.length ?? 0)}
                </span>
              </button>
            ) : null}
          </div>

          <div className="relative flex min-h-0 min-w-0 flex-1 flex-col">
            {picking ? (
              <div
                role="group"
                aria-label={t("web.tv.groups.browse")}
                className="absolute inset-0 z-20 px-3 pb-2 sm:px-4"
              >
                <GroupPicker
                  tone="hud"
                  groups={sourceGroups.data ?? []}
                  value={sourceName ?? null}
                  onChoose={(name) => chooseGroup(name === null ? ALL_GROUP : SOURCE + name)}
                  className="h-full"
                />
              </div>
            ) : null}
            {!picking && arrived && q && list.searchPartial ? (
              <p role="status" className="px-5 py-2 text-center text-sm text-[var(--hud-ash)]">
                {t("web.tv.search.checkingPrograms")}
              </p>
            ) : null}
            {!picking && previousFailed ? pageFailure("previous") : null}
            {rows.length > 0 ? (
              <div
                ref={scrollBoxRef}
                data-tray-scroll=""
                // Holds focus itself for the moment its rows are replaced under it.
                tabIndex={-1}
                onKeyDown={handleListKeyDown}
                // The picker stands in the list's place: the rows keep their scroll, unseen and out of reach.
                inert={picking}
                className={cn(
                  "hud-panel-scroll min-h-0 flex-1 overflow-y-auto overscroll-contain px-2 outline-none sm:px-3",
                  picking && "invisible",
                )}
              >
                <ul
                  aria-label={t("web.tv.player.channels")}
                  // Another list is on its way; the rows shown are the last one's.
                  aria-busy={!arrived || q !== search.trim() || undefined}
                  className="relative m-0 list-none p-0"
                  style={{ height: virtualizer.getTotalSize() }}
                >
                  {drawn.map((item) => {
                    const entry = rows[item.index];
                    if (!entry) return null;
                    return (
                      <li
                        key={entry.channel.id}
                        data-index={item.index}
                        // Its place in the whole list, of which these rows are a stretch.
                        aria-setsize={list.total}
                        aria-posinset={list.offset + item.index + 1}
                        className="absolute inset-x-0 top-0"
                        style={{ height: rowPx, transform: `translateY(${item.start}px)` }}
                      >
                        <TrayRow
                          entry={entry}
                          nowMs={nowMs}
                          numberChars={numberChars}
                          current={entry.channel.id === currentId}
                          tabStop={item.index === activeIndex}
                          onFocus={() => setActiveId(entry.channel.id)}
                          timeZone={timeZone}
                          onPick={pick}
                        />
                      </li>
                    );
                  })}
                </ul>
              </div>
            ) : picking || (arrived && q && list.searchPartial) ? null : (
              <ChannelTrayEmpty
                text={emptyText}
                onClearSearch={
                  searching && (refused || !list.isError)
                    ? () => {
                        setSearch("");
                        searchRef.current?.focus();
                      }
                    : undefined
                }
                onRetry={list.isError && !refused ? () => readForLineup.current() : undefined}
              />
            )}
            {!picking && nextFailed ? pageFailure("next") : null}
          </div>
        </div>
      </div>
    </PlayerModalDialog>
  );
}
