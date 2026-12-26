import { useDebounce } from "@/hooks/useDebounce";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { v2ErrorText } from "@/api/v2/request";
import {
  explicitlyHidden,
  isTVDisabled,
  type TVChannel,
  type TVCollection,
  type TVOnNowItem,
} from "@/api/v2/tv";
import { ContinueWatching } from "@/components/tv/ContinueWatching";
import { OnNowCard } from "@/components/tv/OnNowCard";
import { OnNowRow } from "@/components/tv/OnNowRow";
import { panelOfOnNow } from "@/components/tv/panelData";
import { ProgramSheet } from "@/components/tv/ProgramSheet";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useSettingValue } from "@/hooks/queries/settingValues";
import { useQueryClient } from "@tanstack/react-query";
import {
  searchRefreshMs,
  tvKeys,
  useSetTVFavorite,
  useTVListCount,
  useTVOnNowBlocks,
  useTVUncollectedCount,
  useTVProfileId,
} from "@/hooks/queries/tv";
import { GUIDE_BLOCK_ROWS, guideFilterKey } from "@/lib/tv/guideBlocks";
import { useDockedChannelId } from "@/components/tv/useDockedChannelId";
import { useOnNowWindow } from "@/hooks/useOnNowWindow";
import { useOnScreen } from "@/hooks/useOnScreen";
import { useTVPlaying, type TVPlaying } from "@/hooks/useTVPlaying";
import { ON_NOW_IDLE_REFRESH_MS, useRefreshAt } from "@/hooks/useRefreshAt";
import { useServerNow } from "@/hooks/useServerNow";
import { useT } from "@/i18n";
import { SETTING_KEYS } from "@/lib/settingsContract";
import type { OnNowLayout } from "@/lib/tv/guideView";
import { nextOnNowChangeMs } from "@/lib/tv/onNow";
import { serverClockOffsetMs } from "@/lib/tv/serverClock";
import { ShelfCards, ShelfTitle } from "./ShelfCards";
import { useOnNowShelves, SHELF_PLACEHOLDERS } from "./useOnNowShelves";
import { GuideEmpty, GuideError, type GuideFilter } from "./GuideEmpty";

interface OnNowViewProps {
  savedId?: string;
  filter: GuideFilter;
  timeZone: string;
  layout: OnNowLayout;
  /** The layout is not known yet (a first visit, the lineup not counted): nothing is read. */
  layoutPending?: boolean;
  /** The profile's collections, in their order: the shelves. */
  collections: readonly TVCollection[] | undefined;
  /** Narrows the page to one shelf's channels. */
  onShowAll: (shelf: { collection?: string; favorites?: boolean }) => void;
  /** Shows every group again: the way out of a group that has no channels. */
  onAllGroups?: () => void;
  /** Shows programs of every kind again. */
  onAllKinds?: () => void;
  onClearSearch?: () => void;
  /** A read answered that TV channels were turned off. */
  onDisabled: () => void;
}

/** A search is sent to the server after this pause in typing. */
const SEARCH_PAUSE_MS = 250;
// How many channels to draw initially and add near the end of the list.
const DRAW_STEP: Record<OnNowLayout, number> = { cards: 24, shelves: 24, list: 36 };
// The key a card is watched under says which shelf drew it: a favorite channel
// is drawn in two.
const shelfKey = (shelfId: string, channelId: string) => `${shelfId}\n${channelId}`;
const channelOfKey = (key: string) => key.slice(key.indexOf("\n") + 1);

const FIRST_BLOCK = [0] as const;

const CARD_GRID =
  "grid list-none gap-x-5 gap-y-7 [grid-template-columns:repeat(auto-fill,minmax(min(100%,14.5rem),1fr))]";

/** A row with a program on air: one the details can be made of. */
const onAir = (item: TVOnNowItem | undefined) => (item?.now ? item : undefined);

/**
 * A channel's own On Now read as a lineup's item: the program on air at this
 * moment and the ones after it. Undefined until the read has answered.
 */
function itemOfPlaying(playing: TVPlaying): TVOnNowItem | undefined {
  if (!playing.known || !playing.channel) return undefined;
  return {
    channel: playing.channel,
    ...(playing.now ? { now: playing.now } : { reason: playing.reason ?? "no_program" }),
    ...(playing.upcoming[0] ? { next: playing.upcoming[0] } : {}),
    ...(playing.upcoming.length > 0 ? { upcoming: playing.upcoming } : {}),
  };
}

/**
 * Live TV's landing view: what every channel shows now, as cards, as shelves
 * of cards by collection, or as a dense list. It reads On Now in blocks of 50
 * channels by their place in the list, as many as are drawn, so the first
 * screen is one read at any lineup size and the lineup is never read through.
 * Counts come from the server's length of each list. A search asks the server
 * for channels by name and number, and by what they have on now or later.
 *
 * A block is asked for once while it is on its way; one that failed is said,
 * and asked for again when the viewer says so, never by itself in a loop.
 * What is on screen is read again when a program on it ends, block by block
 * (what is off screen when it comes back), and stays in place while the
 * answer comes.
 */
export function OnNowView({
  savedId,
  filter,
  timeZone,
  layout,
  layoutPending = false,
  collections,
  onShowAll,
  onAllGroups,
  onAllKinds,
  onClearSearch,
  onDisabled,
}: OnNowViewProps) {
  const t = useT();
  const nowMs = useServerNow();
  const { collectionId, favoritesOnly, includePersonal, personalOnly, group, kind, search } =
    filter;
  // A kind of program is asked of the server as a search is: its channels
  // come and go with what is on.
  const searching = search.trim() !== "" || kind !== undefined;
  const listFilter = useMemo(
    () => ({ collectionId, favoritesOnly, includePersonal, personalOnly, group }),
    [collectionId, favoritesOnly, includePersonal, personalOnly, group],
  );
  const step = DRAW_STEP[layout];
  const [drawn, setDrawn] = useState(savedId ? GUIDE_BLOCK_ROWS : step);
  // Shelves for the whole lineup: a filter or a search already narrows it.
  const shelving =
    layout === "shelves" &&
    !searching &&
    !collectionId &&
    !favoritesOnly &&
    !personalOnly &&
    !group;
  const favorites = useTVListCount({ favoritesOnly: true }, { enabled: shelving });
  const favoriteCount = favorites.data ?? (favorites.isError ? 0 : undefined);
  // The "Other channels" shelf's length: the server counts the channels in no
  // collection. It holds nothing else up: the other shelves are laid out
  // without it, and a read that failed is said where it goes, with Try again.
  const uncollected = useTVUncollectedCount({ enabled: shelving });
  const uncollectedCount = uncollected.data;
  // Whether there is a shelf besides the channels in none: known before any
  // channel is read. Without one, the page is cards.
  const deciding =
    layoutPending || (shelving && (favoriteCount === undefined || collections === undefined));
  const shelved =
    shelving &&
    !deciding &&
    ((favoriteCount ?? 0) > 0 ||
      (collections ?? []).some((collection) => collection.channel_count > 0));

  const { shelves, otherShelf, otherRef, otherSeen } = useOnNowShelves(
    shelved,
    collections,
    favoriteCount,
    uncollectedCount,
  );

  // With shelves, the list read is the open shelf's: the channels in no
  // collection, which the server keeps (uncollected).
  const readFilter = useMemo(
    () => (shelved ? { ...listFilter, uncollected: true } : listFilter),
    [listFilter, shelved],
  );
  // A search asks the server for channels by name and number, and by the
  // titles of what they have on now and in the next 24 hours, in the whole
  // list however long, after a pause in typing; its answer is read a block at
  // a time as it is drawn, from its first block for each search.
  const q = useDebounce(search.trim(), SEARCH_PAUSE_MS);
  const [searchDrawn, setSearchDrawn] = useState(step);
  const wanted = `${kind ?? ""} ${q}`;
  const [searchedFor, setSearchedFor] = useState(wanted);
  const [searchTotal, setSearchTotal] = useState<number>();
  const [restart, setRestart] = useState(0);
  if (searchedFor !== wanted) {
    setSearchedFor(wanted);
    setSearchTotal(undefined);
    setRestart(0);
    setSearchDrawn(step);
  }
  const searchFilter = useMemo(() => ({ ...listFilter, kind, q }), [kind, listFilter, q]);
  const listed = layout === "list";
  const shownCount = searching ? searchDrawn : drawn;
  const setShownCount = searching ? setSearchDrawn : setDrawn;
  const { setList, ...range } = useOnNowWindow(shownCount, listed);
  const otherList = useCallback(
    (list: HTMLUListElement | null) => {
      otherRef.current = list;
      setList(list);
    },
    [otherRef, setList],
  );
  const onNow = useTVOnNowBlocks(readFilter, searching ? FIRST_BLOCK : range.blocks, {
    enabled: shelved ? otherShelf !== undefined && (otherSeen || !!savedId) : !deciding,
  });
  const { items } = onNow;
  const searchReady = searching && q === search.trim();
  // The first page identifies the ordering of any later search page.
  const searchBlocks = useMemo(
    () => [
      0,
      ...range.blocks.filter(
        (block) =>
          block > 0 && (searchTotal === undefined || block * GUIDE_BLOCK_ROWS < searchTotal),
      ),
    ],
    [range.blocks, searchTotal],
  );
  const found = useTVOnNowBlocks(searchFilter, searchBlocks, { enabled: searchReady });
  if (searchReady && found.total !== undefined && found.total !== searchTotal)
    setSearchTotal(found.total);
  const foundItems = searchReady ? found.items : undefined;
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const { mutate: setFavorite } = useSetTVFavorite();
  const reading = searching ? found : onNow;
  const disabled = reading.isError && isTVDisabled(reading.error);
  useEffect(() => {
    if (disabled) onDisabled();
  }, [disabled, onDisabled]);

  const searchFailed = searchReady && found.isError;
  const blocked =
    reading.isFetching || reading.stale || reading.failedBlock !== undefined || reading.drifted;
  const count = reading.total ?? 0;
  const moreToDraw = count > shownCount && !reading.drifted && !reading.isError;
  const maxDrawn = Math.max(step, count);
  if (!blocked && !reading.isError && reading.total !== undefined && shownCount > maxDrawn) {
    setShownCount(maxDrawn);
  }
  // A cursor cannot protect offset reads from a change between blocks.
  // Reopen the search once, invalidating the other pages for the next scroll.
  // If it keeps changing, wait for the viewer instead of spinning at the end.
  const reopen = () => {
    setRestart(restart + 1);
    setSearchDrawn(Math.min(GUIDE_BLOCK_ROWS, searchDrawn));
  };
  const reordered = searchReady && found.drifted && !found.isFetching;
  if (
    reordered &&
    restart === 0 &&
    !found.stale &&
    !found.isError &&
    found.failedBlock === undefined
  ) {
    reopen();
  }
  useEffect(() => {
    if (!restart) return;
    void queryClient.invalidateQueries(
      {
        queryKey: [...tvKeys.onNowBlocks(profileId), guideFilterKey(searchFilter)],
      },
      { cancelRefetch: false },
    );
  }, [profileId, queryClient, restart, searchFilter]);
  const windowed = range.style !== undefined;
  const shown = useMemo(() => {
    if (!searching && !items && !windowed) return undefined;
    // The window stays in place while a previously unseen range is read.
    const end = reading.total === undefined && windowed ? range.to : Math.min(range.to, count);
    return Array.from({ length: Math.max(0, end - range.from) }, (_, at) =>
      reading.byPosition.get(range.from + at),
    );
  }, [count, items, range.from, range.to, reading.byPosition, reading.total, searching, windowed]);

  // Keep space for numbers once a numbered channel has been seen, including
  // when the window subsequently moves past it.
  const [numbered, setNumbered] = useState(false);
  if (!numbered && reading.readItems?.some((item) => item.channel.number)) setNumbered(true);

  // Read again when the first program on screen ends, or the first gap fills:
  // the blocks on screen, and no other. One off screen is read again when it
  // comes back, its programs having ended by then. Coalesce intersection churn
  // while scrolling so entering/exiting cards do not re-render OnNowView every row.
  const { observe, keys: onScreen } = useOnScreen("200px", 150);
  const onScreenIds = useMemo(
    () => (onScreen === null ? null : new Set([...onScreen].map(channelOfKey))),
    [onScreen],
  );
  const nextChangeMs = useMemo(() => {
    return nextOnNowChangeMs(
      (shown ?? []).filter(
        (item): item is TVOnNowItem =>
          !!item && (onScreenIds === null || onScreenIds.has(item.channel.id)),
      ),
    );
  }, [onScreenIds, shown]);
  const refreshShown = () => {
    if (reading.isError || reading.failedBlock !== undefined) return;
    // A search's order changes as programs start and end: it is read again whole.
    if (onScreenIds === null || searching) return reading.refresh();
    const wanted = new Set<number>();
    for (const id of onScreenIds) {
      const block = reading.blockOf.get(id);
      if (block !== undefined) wanted.add(block);
    }
    reading.refreshBlocks(wanted);
  };
  // Channels outside the window can start matching before any of the
  // visible programs end. The first answer may still be missing titles.
  const checkSearchAt =
    found.answeredAtMs + serverClockOffsetMs() + searchRefreshMs(found.searchPartial);
  useRefreshAt(
    searching ? Math.min(nextChangeMs ?? Infinity, checkSearchAt) : nextChangeMs,
    refreshShown,
    {
      // Whichever read gives the cards shown: the list's, or a search's.
      enabled:
        !blocked &&
        !reading.isError &&
        (searching ? foundItems !== undefined : items !== undefined),
      idleMs: ON_NOW_IDLE_REFRESH_MS,
      minGapMs: found.searchPartial ? searchRefreshMs(true) : undefined,
    },
  );

  // More channels are drawn as the end of the list nears. The button does the
  // same for the keyboard, and for a browser that cannot watch the list's end.
  // Each step is from what this render drew and read: however often the end
  // is said to be near before the next render, it is one step.
  const more = () => {
    if (blocked || !moreToDraw) return;
    setShownCount(Math.min(count, shownCount + step));
  };
  const moreLatest = useRef(more);
  useEffect(() => {
    moreLatest.current = more;
  });
  const moreRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const element = moreRef.current;
    if (!element || !moreToDraw || typeof IntersectionObserver === "undefined") return;
    // Watched again whenever what is drawn or read changes: an end still near
    // after a block arrives asks for the next, while there is one to ask for.
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((entry) => entry.isIntersecting)) moreLatest.current();
      },
      { rootMargin: "600px" },
    );
    observer.observe(element);
    return () => observer.disconnect();
  }, [blocked, moreToDraw, shownCount]);

  // The channel this device watched last. It need not be among the cards
  // (another collection is shown), or in the lists at all (a channel the
  // profile hid still tunes): its own On Now read answers then.
  const lastChannel = useSettingValue<string | null>(SETTING_KEYS.TV_LAST_CHANNEL);
  const lastChannelId = useDockedChannelId() || lastChannel.value || undefined;
  const lastLoaded = items?.find((item) => item.channel.id === lastChannelId);
  // Also when the cards hold it: a lineup's item is for the instant it was
  // read, and the panel would go on naming a short clip that has ended. Its
  // own read is walked by the clock. The lineup's item stands in until that
  // read answers, and if it says the channel is gone.
  const lastPlaying = useTVPlaying(lastChannelId, {
    enabled: lastChannelId !== undefined && (items !== undefined || shelved) && !searching,
  });
  const lastItem = useMemo<TVOnNowItem | undefined>(
    () => itemOfPlaying(lastPlaying) ?? lastLoaded,
    [lastLoaded, lastPlaying],
  );

  // The details follow the channel, so they show what it plays after a reload.
  const [details, setDetails] = useState<{ channelId: string; item: TVOnNowItem } | null>(null);
  const detailsFor = details?.channelId ?? null;
  // A card names one program after the one on air. While the details are
  // open, the channel's own read lists the ones after it, kept right by the
  // clock: one small request, and the details show without waiting for it.
  // These are the programs that will play. The Full Guide's panel lists what
  // the guide shows instead, where a run of them is one block.
  const detailsPlaying = useTVPlaying(detailsFor ?? undefined, { enabled: detailsFor !== null });
  // The read's answer while it names a program on air. Before it answers,
  // when it fails, and when it names none (the program on the card has just
  // ended), the details are of what the card shows: the lists read hold it,
  // or the card that opened them (a shelf's, a search's, past the first block).
  const detailsRead = itemOfPlaying(detailsPlaying);
  const detailsItem =
    details === null
      ? null
      : detailsRead?.now
        ? detailsRead
        : (onAir(items?.find((item) => item.channel.id === details.channelId)) ??
          onAir(foundItems?.find((item) => item.channel.id === details.channelId)) ??
          onAir(lastItem?.channel.id === details.channelId ? lastItem : undefined) ??
          details.item);
  const detailsPanel = useMemo(
    () => (detailsItem ? panelOfOnNow(detailsItem) : null),
    [detailsItem],
  );
  // The button that opened the details gets focus back when they close.
  const detailsOpenerRef = useRef<HTMLElement | null>(null);
  const rootRef = useRef<HTMLDivElement>(null);
  const openDetails = useCallback((item: TVOnNowItem) => {
    detailsOpenerRef.current =
      document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setDetails({ channelId: item.channel.id, item });
  }, []);

  const toggleFavorite = useCallback(
    (channel: TVChannel) =>
      setFavorite(
        { channelId: channel.id, favorite: !channel.favorite },
        { onError: (error) => toast.error(v2ErrorText(error, t("web.tv.favorite.saveFailed"))) },
      ),
    [setFavorite, t],
  );

  // A shelf with a filter of its own reads its cards, and again, by itself.
  const shelfCard = useCallback(
    (item: TVOnNowItem) => (
      <OnNowCard
        item={item}
        nowMs={nowMs}
        timeZone={timeZone}
        onToggleFavorite={toggleFavorite}
        onDetails={openDetails}
      />
    ),
    [nowMs, openDetails, timeZone, toggleFavorite],
  );

  const placeholders = (count: number) =>
    Array.from({ length: count }, (_, index) =>
      listed ? (
        <Skeleton key={index} className="h-14 w-full rounded-xl" />
      ) : (
        <div key={index} className="flex w-full flex-col gap-2">
          <Skeleton className="aspect-video w-full rounded-xl" />
          <Skeleton className="h-4 w-2/5 rounded" />
          <Skeleton className="h-5 w-4/5 rounded" />
        </div>
      ),
    );

  const loading = (count: number) => (
    <div
      role="status"
      aria-label={t("web.tv.onNow.loading")}
      className={listed ? "flex flex-col gap-2" : CARD_GRID}
    >
      {placeholders(count)}
    </div>
  );

  if (!shelved && shown === undefined) {
    if (onNow.isError && !disabled) {
      return (
        <GuideError
          error={onNow.error}
          fallback={t("web.tv.onNow.loadFailed")}
          onRetry={onNow.refresh}
        />
      );
    }
    return loading(listed ? 10 : 8);
  }

  const card = (item: TVOnNowItem, observeKey?: string) => (
    <OnNowCard
      item={item}
      nowMs={nowMs}
      timeZone={timeZone}
      onToggleFavorite={toggleFavorite}
      onDetails={openDetails}
      observe={observe}
      observeKey={observeKey}
      // Virtualization already limits mounted rows; avoid fighting content-visibility:auto.
      className={windowed ? "[content-visibility:visible]" : undefined}
    />
  );
  // The channels in no collection before their first block is in: places
  // for them, not an empty shelf.
  const othersLooked = !shown && (!otherSeen || onNow.isFetching);
  const entries = shown?.map((item, position) => {
    const index = range.from + position;
    return (
      <li
        key={item?.channel.id ?? index}
        data-saved-channel={item?.channel.id === savedId ? savedId : undefined}
        {...range.measure(index)}
        aria-hidden={!item || undefined}
        aria-posinset={index + 1}
        aria-setsize={count}
        className={listed ? "border-border/60 min-w-0 border-b last:border-b-0" : "flex min-w-0"}
      >
        {!item ? (
          placeholders(1)
        ) : listed ? (
          <OnNowRow
            item={item}
            nowMs={nowMs}
            timeZone={timeZone}
            onToggleFavorite={toggleFavorite}
            onDetails={openDetails}
            observe={observe}
            className={windowed ? "[content-visibility:visible]" : undefined}
          />
        ) : (
          card(item, shelved ? shelfKey("other", item.channel.id) : undefined)
        )}
      </li>
    );
  });

  const failed = reading.isError || reading.failedBlock !== undefined;
  const showInList = windowed && !!shown?.length;
  const failure =
    !disabled && (reordered || failed) ? (
      <GuideError
        error={reading.error ?? reading.failedError}
        fallback={t("web.tv.onNow.loadFailed")}
        onRetry={reordered ? reopen : reading.retryFailed}
        onClearSearch={search.trim() ? onClearSearch : undefined}
        compact={showInList}
      />
    ) : null;
  const channelList = (
    <div className="relative min-w-0">
      {/* The failed page can leave the window before the viewer reaches the
          list's end. Keep its retry in view, without shifting the rows. */}
      {failure && showInList ? (
        <div className="sticky top-[calc(5rem+var(--impersonation-banner-height))] z-20 h-0 lg:top-[calc(0.5rem+var(--impersonation-banner-height))]">
          {failure}
        </div>
      ) : null}
      <ul
        ref={shelved ? otherList : setList}
        style={range.style}
        aria-label={shelved ? undefined : t("web.tv.view.onNow")}
        data-numbered={numbered ? "" : undefined}
        className={listed ? "group/lineup flex list-none flex-col" : CARD_GRID}
      >
        {entries}
        {othersLooked && otherShelf
          ? placeholders(Math.min(otherShelf.count, SHELF_PLACEHOLDERS)).map((place, index) => (
              <li key={`place-${index}`} aria-hidden="true" className="flex min-w-0">
                {place}
              </li>
            ))
          : null}
      </ul>
    </div>
  );

  function listContent() {
    if (shown?.length) return channelList;
    if (searchFailed) return null;
    // A partial index can still find matches after the first empty page.
    if (searching && (foundItems === undefined || found.searchPartial)) return loading(4);
    return (
      <GuideEmpty
        filter={filter}
        onAllGroups={onAllGroups}
        onAllKinds={onAllKinds}
        onClearSearch={onClearSearch}
      />
    );
  }

  return (
    // Focusable by script only: where focus lands when nothing else is left.
    <div ref={rootRef} tabIndex={-1} className="flex flex-col gap-6 outline-none">
      {lastItem &&
      !searching &&
      !explicitlyHidden(lastItem.channel) &&
      (!personalOnly || lastItem.channel.personal) ? (
        <ContinueWatching
          item={lastItem}
          nowMs={nowMs}
          timeZone={timeZone}
          onDetails={openDetails}
        />
      ) : null}

      {shelved ? (
        <>
          {shelves.map((shelf) => (
            <section
              key={shelf.id}
              aria-label={shelf.name}
              data-testid="on-now-shelf"
              className="flex min-w-0 flex-col gap-3"
            >
              {shelf.showAll ? (
                <ShelfCards
                  name={shelf.name}
                  favoritesOnly={shelf.showAll.favorites}
                  collectionId={shelf.showAll.favorites ? undefined : shelf.showAll.collection}
                  count={shelf.count}
                  card={shelfCard}
                  onShowAll={onShowAll}
                />
              ) : (
                <>
                  <ShelfTitle name={shelf.name} count={shelf.count} />
                  {channelList}
                </>
              )}
            </section>
          ))}
          {uncollected.isError ? (
            <GuideError
              error={uncollected.error}
              fallback={t("web.tv.onNow.loadFailed")}
              onRetry={() => void uncollected.refetch()}
            />
          ) : null}
        </>
      ) : (
        listContent()
      )}

      {searchReady && found.searchPartial && !searchFailed ? (
        <p role="status" className="text-muted-foreground text-center text-sm">
          {t("web.tv.search.checkingPrograms")}
        </p>
      ) : null}
      {showInList ? null : failure}
      {!failure && moreToDraw ? (
        <div ref={moreRef} className="flex justify-center py-2">
          <Button type="button" variant="outline" onClick={() => more()}>
            {t("web.tv.onNow.showMore")}
          </Button>
        </div>
      ) : null}

      <ProgramSheet
        panel={detailsPanel}
        onClose={() => setDetails(null)}
        // The card that opened the details can be gone when they close (a
        // favorite turned off leaves its shelf, or empties the list): the
        // view's first link then, or the view itself when it has none.
        returnFocusTo={() =>
          detailsOpenerRef.current?.isConnected
            ? detailsOpenerRef.current
            : (rootRef.current?.querySelector<HTMLElement>("a[href]") ?? rootRef.current)
        }
        nowMs={nowMs}
        timeZone={timeZone}
        onToggleFavorite={toggleFavorite}
      />
    </div>
  );
}
