import type { TVProgramKind } from "@/api/v2/tv";
import { useSidebarImmersion } from "@/lib/sidebarImmersion";
import { useCallback, useDeferredValue, useEffect, useMemo, useRef, useState } from "react";
import { Navigate, useLocation, useMatch, useSearchParams } from "react-router";
import {
  EyeOff,
  FolderCog,
  GalleryHorizontalEnd,
  Funnel,
  Star,
  LayoutGrid,
  List,
  Rows3,
  Search,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { useAddressParams, useAddressSearch } from "@/hooks/useAddressSearch";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useTVGroups } from "@/hooks/queries/tvGroups";
import { groupKey, sameGroup } from "@/lib/tv/groups";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";
import { GroupsDialog } from "./GroupsDialog";
import { v2ErrorText } from "@/api/v2/request";
import PageUnavailable from "@/components/PageUnavailable";
import { RouteLoading } from "@/components/RouteLoading";
import { SEPARATOR } from "@/components/tv/channelName";
import { DockedChannelContext } from "@/components/tv/useDockedChannelId";
import {
  browseOf,
  WatchEntryContext,
  type WatchEntry,
  type WatchEntryState,
} from "@/components/tv/watchEntry";
import { CollectionsDialog } from "@/components/tv/CollectionsDialog";
import { TimeZoneDialog } from "@/components/tv/TimeZoneDialog";
import { Button } from "@/components/ui/button";
import {
  useLiveTVAvailable,
  useSetTVCollectionHidden,
  useTVListCount,
  useTVCollections,
  useTVProfileId,
} from "@/hooks/queries/tv";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useServerNow } from "@/hooks/useServerNow";
import { useTVTimeZone } from "@/hooks/useTVTimeZone";
import { useAppLanguage, useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { formatCount } from "@/lib/numberFormat";
import { SEARCH_MAX_CHARS } from "@/lib/tv/search";
import { LIVE_WATCH_PATH } from "@/lib/tv/paths";
import {
  defaultOnNowLayout,
  guideViewFromAddress,
  readGuideFilter,
  readGuideGroup,
  readGuideView,
  rememberGuideFilter,
  rememberGuideGroup,
  readOnNowLayout,
  rememberGuideView,
  rememberOnNowLayout,
  type GuideView,
  type OnNowLayout,
} from "@/lib/tv/guideView";
import { formatGuideDay, timeZoneAbbreviation, timeZoneName } from "@/lib/tv/timeZone";
import { readGuideTarget } from "@/lib/tv/upcomingMatch";
import { cn } from "@/lib/utils";
import { FullGuideView } from "./FullGuideView";
import { ProgramTypeFilter } from "./ProgramTypeFilter";
import { OnNowView } from "./OnNowView";

const FAVORITES_FILTER = "favorites";
// The Undo toast stays long enough to read and reach; Collections is the way
// back after it.
const UNDO_TOAST_MS = 10_000;

/** Live TV: what the profile's channels show now, and the guide of what they show when. */
export default function LiveTV() {
  const t = useT();
  useDocumentTitle(t("web.tv.title"));
  const capability = useLiveTVAvailable();
  const profileId = useTVProfileId();
  const tunedId = useMatch(`${LIVE_WATCH_PATH}/:channelId`)?.params.channelId;
  const [searchParams] = useSearchParams();
  const browse = browseOf(searchParams);
  const watchEntry = useMemo<WatchEntry>(
    () => ({ replace: !!tunedId, state: { browse, profile: profileId } }),
    [browse, profileId, tunedId],
  );
  const { pathname, state } = useLocation();
  const madeFor = (state as WatchEntryState | null)?.profile;

  if (capability.isPending) return <RouteLoading />;
  if (!capability.available) {
    return (
      <PageUnavailable
        title={t("web.tv.unavailable.title", { label: t("web.tv.title") })}
        description={t("web.tv.unavailable.body")}
        onRetry={capability.isError ? capability.refetch : undefined}
      />
    );
  }
  // The page or the way back to it was another profile's: its search and filters are not for this one.
  if (madeFor !== undefined && madeFor !== profileId)
    return <Navigate to={pathname} replace state={{ profile: profileId }} />;
  // One page per profile: another profile in this tab starts from its own choices.
  return (
    <DockedChannelContext.Provider value={tunedId}>
      <WatchEntryContext.Provider value={watchEntry}>
        <LiveTVPage key={profileId ?? ""} profileId={profileId} onDisabled={capability.refetch} />
      </WatchEntryContext.Provider>
    </DockedChannelContext.Provider>
  );
}

/** The address without the program the guide was opened at, nor the other keys named. */
function withoutTarget(params: URLSearchParams, ...keys: string[]): URLSearchParams {
  const next = new URLSearchParams(params);
  for (const key of ["channel", "at", ...keys]) next.delete(key);
  return next;
}

const chipClass = (active: boolean) =>
  cn(
    "focus-visible:ring-ring tv-touch inline-flex max-w-full wrap-anywhere items-center gap-1.5 rounded-full px-3 py-2 text-[0.8125rem] font-semibold transition-colors duration-150 outline-none focus-visible:ring-2 @max-[19rem]/tv:gap-1 @max-[19rem]/tv:px-1.5",
    active
      ? "bg-primary text-primary-foreground"
      : "bg-surface text-muted-foreground hover:bg-surface-hover hover:text-foreground",
  );

function LiveTVPage({
  profileId,
  onDisabled,
}: {
  /** The profile whose page this is; what it remembers is read and written under it. */
  profileId: string | null;
  onDisabled: () => void;
}) {
  const t = useT();
  // The day and the time come from plain helpers; follow language changes.
  useAppLanguage();
  const [searchParams, setSearchParams] = useAddressParams();
  // The address as it is now, for a write that answers after the page moved
  // on: an updater handed to setSearchParams gets the address of the render
  // that made it.
  const addressNow = useRef(searchParams);
  useEffect(() => {
    addressNow.current = searchParams;
  }, [searchParams]);
  // An address that names any of the three is taken whole: none of what was kept is added to it.
  const addressHasFilter =
    searchParams.has("collection") || searchParams.has("show") || searchParams.has("group");
  // The collection or favorites the profile left the page on come back on a
  // plain visit, from the first render: the page never draws, or reads, every
  // channel first. An address that names a filter stands as it is, and is
  // not remembered: a link is not a choice.
  // A collection and a group are one pick. What was left when they were two
  // is read as the group: it narrowed the collection then, so it is the
  // narrower of the two, and the collection is let go (forgetCollection).
  const [restored] = useState(() => {
    if (addressHasFilter) return { filter: null, group: null, forgetCollection: false };
    const filter = readGuideFilter(profileId);
    const group = readGuideGroup(profileId);
    const forgetCollection = filter !== null && "collection" in filter && group !== null;
    return { filter: forgetCollection ? null : filter, group, forgetCollection };
  });
  const [kept, setKept] = useState(restored.filter);
  // The group the page was narrowed to comes back with them, or alone.
  const [keptGroup, setKeptGroup] = useState(restored.group);
  const group = (addressHasFilter ? searchParams.get("group")?.trim() : keptGroup) || undefined;
  const collections = useTVCollections();
  // A collection the profile is no longer offered is not put back.
  const keptGone =
    kept !== null &&
    "collection" in kept &&
    collections.data !== undefined &&
    !collections.data.some((collection) => collection.id === kept.collection);
  const pending = addressHasFilter || keptGone ? null : kept;
  const collectionParam = pending
    ? "collection" in pending
      ? pending.collection
      : null
    : searchParams.get("collection");
  const favoritesOnly = pending
    ? "favorites" in pending
    : searchParams.get("show") === FAVORITES_FILTER;
  // An address that names a collection and a group is read as the group, as
  // what was left is (restored above).
  const collectionId = favoritesOnly || group ? undefined : (collectionParam ?? undefined);
  const groupOverCollection = group !== undefined && searchParams.has("collection");

  // The view the profile showed last on this browser. A browser that keeps
  // nothing starts on the default each time; the switch works either way.
  // An address that asks for a view (`?view=grid`) stands over it for as long
  // as it says so, back and forward included.
  const [chosenView, setChosenView] = useState<GuideView>(() => readGuideView(profileId));
  const view = guideViewFromAddress(searchParams.get("view")) ?? chosenView;
  // The guide is wide: it takes the sidebar's room, as an item's page does. On Now keeps the sidebar.
  useSidebarImmersion(view === "grid");
  const chooseView = (next: GuideView) => {
    setChosenView(next);
    rememberGuideView(profileId, next);
    // The viewer's own choice replaces what the address asked for.
    if (searchParams.has("view")) setSearchParams((previous) => withoutTarget(previous, "view"));
  };
  // How On Now lists the channels; until the viewer picks, by the lineup's size.
  const [pickedLayout, setPickedLayout] = useState(() => readOnNowLayout(profileId));

  const shortGuide = useMediaQuery("(max-height: 500px) and (min-width: 568px)") && view === "grid";
  const narrowSearch = useMediaQuery("(max-width: 360px)");
  const [showFilters, setShowFilters] = useState(false);
  const [search, setSearch] = useAddressSearch();
  const deferredSearch = useDeferredValue(search);

  const nowMs = useServerNow();
  // The counts come from the lists' lengths: never the whole lineup's channels.
  const lineupCount = useTVListCount({});
  const channelCount = lineupCount.data;
  const favoriteCount = useTVListCount({ favoritesOnly: true }).data;
  const setCollectionHidden = useSetTVCollectionHidden();
  const { timeZone, chosen: chosenTimeZone } = useTVTimeZone();
  const [collectionsOpen, setCollectionsOpen] = useState(false);
  const [timeZoneOpen, setTimeZoneOpen] = useState(false);

  // A collection the profile is no longer offered cannot filter anything.
  const collectionGone =
    collectionId !== undefined &&
    collections.data !== undefined &&
    !collections.data.some((collection) => collection.id === collectionId);
  // The address catches up with the filter that was put back, so it can be
  // copied and reloaded; what is drawn does not change when it does.
  const pendingGroup = addressHasFilter ? null : keptGroup;
  useEffect(() => {
    if (!pending && !pendingGroup) return;
    setSearchParams((previous) => {
      if (previous.has("collection") || previous.has("show") || previous.has("group"))
        return previous;
      const next = new URLSearchParams(previous);
      if (pending && "favorites" in pending) next.set("show", FAVORITES_FILTER);
      else if (pending) next.set("collection", pending.collection);
      if (pendingGroup) next.set("group", pendingGroup);
      return next;
    });
  }, [pending, pendingGroup, setSearchParams]);
  useEffect(() => {
    if (restored.forgetCollection) rememberGuideFilter(profileId, null);
  }, [profileId, restored.forgetCollection]);
  useEffect(() => {
    if (!groupOverCollection) return;
    setSearchParams((previous) => {
      const next = new URLSearchParams(previous);
      next.delete("collection");
      return next;
    });
  }, [groupOverCollection, setSearchParams]);
  useEffect(() => {
    if (!collectionGone) return;
    // A collection that is gone is not brought back next time either.
    const remembered = readGuideFilter(profileId);
    if (remembered && "collection" in remembered && remembered.collection === collectionId)
      rememberGuideFilter(profileId, null);
    setSearchParams((previous) => {
      const next = new URLSearchParams(previous);
      next.delete("collection");
      return next;
    });
  }, [collectionGone, collectionId, profileId, setSearchParams]);

  const setFilter = useCallback(
    // `everyGroup` drops the group as well: "All" is every channel. A
    // collection drops it too: collections and groups are picked in one
    // control, one or the other.
    (next: { collection?: string; favorites?: boolean; everyGroup?: boolean }) => {
      setKept(null);
      const dropGroup = next.everyGroup || next.collection !== undefined;
      if (dropGroup) {
        setKeptGroup(null);
        rememberGuideGroup(profileId, null);
      }
      rememberGuideFilter(
        profileId,
        next.favorites
          ? { favorites: true }
          : next.collection
            ? { collection: next.collection }
            : null,
      );
      setSearchParams((previous) => {
        const params = withoutTarget(previous);
        params.delete("collection");
        params.delete("show");
        if (dropGroup) params.delete("group");
        // "All" is every channel, whatever is on.
        if (next.everyGroup) params.delete("type");
        // A group put back from memory and not yet in the address goes with the choice.
        else if (pendingGroup && !params.has("group")) params.set("group", pendingGroup);
        if (next.favorites) params.set("show", FAVORITES_FILTER);
        else if (next.collection) params.set("collection", next.collection);
        return params;
      });
    },
    [pendingGroup, profileId, setSearchParams],
  );

  const activeCollection = collections.data?.find((collection) => collection.id === collectionId);
  const hideActiveCollection = () => {
    if (!activeCollection) return;
    const { id, name } = activeCollection;
    // The filter goes first: a read for a collection that was just hidden
    // answers "not found". It comes back if the write fails.
    setFilter({});
    setCollectionHidden.mutate(
      { collectionId: id, hidden: true },
      {
        onSuccess: () => {
          toast.success(t("web.tv.collections.hiddenToast", { name }), {
            description: t("web.tv.collections.hiddenToastHint"),
            duration: UNDO_TOAST_MS,
            action: {
              label: t("web.tv.collections.undo"),
              onClick: () =>
                setCollectionHidden.mutate(
                  { collectionId: id, hidden: false },
                  {
                    onError: () => toast.error(t("web.tv.collections.undoFailed", { name })),
                  },
                ),
            },
          });
        },
        onError: (error) => {
          // Unless the viewer has picked another filter, or a group,
          // meanwhile: read from the address as it is now, as this answer
          // comes after the render that sent it. The collection is still
          // there to come back to next time, too.
          const now = addressNow.current;
          if (!now.has("collection") && !now.has("show") && !now.has("group")) {
            const params = new URLSearchParams(now);
            params.set("collection", id);
            setSearchParams(params);
          }
          if (readGuideFilter(profileId) === null && readGuideGroup(profileId) === null)
            rememberGuideFilter(profileId, { collection: id });
          toast.error(v2ErrorText(error, t("web.tv.collections.saveFailed")));
        },
      },
    );
  };

  // A group, by the name the server lists it under: with favorites it shows
  // the channels in both. Collections and groups are picked in one control,
  // so a group takes the place of a collection. The address holds it, and
  // the profile's memory; the views read that group's channels from the server.
  const chooseGroup = (next: string | null) => {
    // What was put back from memory is done with: the choice stands from here.
    setKeptGroup(null);
    rememberGuideGroup(profileId, next);
    if (next && (collectionId !== undefined || (pending && "collection" in pending))) {
      setKept(null);
      rememberGuideFilter(profileId, null);
    }
    setSearchParams((previous) => {
      const params = withoutTarget(previous);
      if (next) {
        params.set("group", next);
        params.delete("collection");
      } else params.delete("group");
      // Favorites, or a collection when no group is picked, put back from
      // memory and not yet in the address goes with it, or the address
      // would name the group alone.
      if (pending && !params.has("collection") && !params.has("show")) {
        if ("favorites" in pending) params.set("show", FAVORITES_FILTER);
        else if (!next) params.set("collection", pending.collection);
      }
      return params;
    });
  };
  // A group from the one control, or its "All channels": with a collection
  // picked, that is every channel, so the collection goes too.
  const choosePick = (next: string | null) => {
    if (next === null && collectionId !== undefined) setFilter({ everyGroup: true });
    else chooseGroup(next);
  };
  const groups = useTVGroups();
  const [groupsOpen, setGroupsOpen] = useState(false);
  // An administrator can leave the sources' groups out: only collections are picked from then.
  const pickerTitle = t(
    groups.data?.length === 0 ? "web.tv.picker.collections" : "web.tv.picker.title",
  );
  // The name as the list writes it, where the address wrote it another way.
  const groupName =
    groups.data?.find((candidate) => sameGroup(candidate.name, group))?.name ?? group;
  // The kind of program on now, held by the address alone: a passing choice,
  // not one a viewer comes back to tomorrow.
  const kindParam = searchParams.get("type");
  const kind = PROGRAM_KINDS.find((candidate) => candidate === kindParam);
  const chooseKind = (next: TVProgramKind | undefined) =>
    setSearchParams((previous) => {
      const params = withoutTarget(previous);
      if (next) params.set("type", next);
      else params.delete("type");
      return params;
    });
  const filter = { collectionId, favoritesOnly, group, kind, search: deferredSearch };
  // The collections as the one control lists them, before the groups.
  const pickerCollections = useMemo(
    () =>
      (collections.data ?? []).map((collection) => ({
        id: collection.id,
        name: collection.name,
        count: collection.channel_count,
      })),
    [collections.data],
  );
  // What the control's chip says is in use: the group, or else the collection.
  const chosenName = group ? groupName : activeCollection?.name;
  const channelParam = searchParams.get("channel");
  const atParam = searchParams.get("at");
  const target = useMemo(() => readGuideTarget(channelParam, atParam), [atParam, channelParam]);
  const layout = pickedLayout ?? defaultOnNowLayout(channelCount);
  // A first visit's layout is the lineup's size's: not known until it is counted.
  const layoutPending = pickedLayout === null && lineupCount.isPending;
  const layoutButton = (value: OnNowLayout, label: string, Icon: typeof LayoutGrid) => (
    <button
      type="button"
      aria-pressed={layout === value}
      aria-label={label}
      title={label}
      onClick={() => {
        setPickedLayout(value);
        rememberOnNowLayout(profileId, value);
      }}
      className={cn(
        "focus-visible:ring-ring tv-touch inline-flex min-h-9 items-center justify-center gap-1.5 rounded-full px-2.5 text-[0.8125rem] font-semibold transition-colors duration-150 outline-none focus-visible:ring-2",
        layout === value
          ? "bg-primary text-primary-foreground"
          : "text-muted-foreground hover:text-foreground",
      )}
    >
      <Icon aria-hidden="true" className="size-4 shrink-0" />
      <span className="@max-[64rem]/tv:sr-only">{label}</span>
    </button>
  );
  const count = (value: number | undefined) =>
    value === undefined ? null : (
      <span className="text-xs font-medium tabular-nums @max-[19rem]/tv:sr-only">
        {formatCount(value)}
      </span>
    );
  const viewButton = (value: GuideView, label: string, Icon: typeof LayoutGrid) => (
    <button
      type="button"
      aria-pressed={view === value}
      onClick={() => chooseView(value)}
      className={cn(
        "focus-visible:ring-ring tv-touch inline-flex min-w-0 flex-auto items-center justify-center gap-1.5 rounded-full px-3 py-1.5 text-sm font-semibold [overflow-wrap:anywhere] transition-colors duration-150 outline-none focus-visible:ring-2 @max-[19rem]/tv:gap-1 @max-[19rem]/tv:px-1.5 @max-[19rem]/tv:py-1",
        view === value
          ? "bg-primary text-primary-foreground"
          : "text-muted-foreground hover:text-foreground",
      )}
    >
      <Icon aria-hidden="true" className="size-4 shrink-0 @max-[15rem]/tv:hidden" />
      {label}
    </button>
  );

  return (
    // The layout around the page already gives it its gutter.
    <div
      className={cn(
        "@container/tv flex min-w-0 flex-col",
        shortGuide ? "gap-1" : "gap-3 @max-[19rem]/tv:gap-1.5",
        view === "on-now" && "pb-6",
      )}
    >
      <div
        className={cn(
          "flex flex-wrap items-center justify-between gap-y-2 @max-[19rem]/tv:gap-y-1",
          shortGuide ? "gap-x-2" : "gap-x-4",
        )}
      >
        <div
          className={cn(
            "min-w-0",
            !shortGuide && "flex flex-wrap items-center gap-x-3 gap-y-1 @3xl/tv:block",
          )}
        >
          <h1
            className={
              shortGuide
                ? "sr-only"
                : "text-2xl font-bold tracking-tight sm:text-3xl @max-[19rem]/tv:text-xl"
            }
          >
            {t("web.tv.title")}
          </h1>
          <div className="text-muted-foreground flex flex-wrap items-center gap-x-2 gap-y-1 text-sm @3xl/tv:mt-1">
            <p className={shortGuide ? "sr-only" : "@max-[36rem]/tv:sr-only"}>
              <span className="text-foreground font-medium tabular-nums">
                {formatGuideDay(nowMs, timeZone)}
                {SEPARATOR}
                {formatTime(nowMs, { timeZone })}
              </span>
              {channelCount !== undefined ? (
                <>
                  {SEPARATOR}
                  {t("web.tv.guide.channelCount", { count: channelCount })}
                </>
              ) : null}
            </p>
            {/* The zone in a few letters: its whole name would wrap the header. */}
            <button
              type="button"
              aria-label={t("web.tv.timeZone.button", { zone: timeZoneName(timeZone, nowMs) })}
              title={t("web.tv.timeZone.button", { zone: timeZoneName(timeZone, nowMs) })}
              onClick={() => setTimeZoneOpen(true)}
              className="border-border bg-surface text-foreground hover:bg-surface-hover focus-visible:ring-ring tv-touch min-h-6 rounded-full border px-2.5 py-0.5 text-xs font-semibold tracking-wide outline-none focus-visible:ring-2"
            >
              {timeZoneAbbreviation(timeZone, nowMs)}
            </button>
          </div>
        </div>
        <div
          className={cn(
            "flex min-w-0 gap-2 @max-[19rem]/tv:gap-1",
            shortGuide
              ? "flex-1 items-center"
              : "w-full flex-col @lg/tv:w-auto @lg/tv:flex-row @lg/tv:items-center",
          )}
        >
          <div
            className={cn(
              "border-input bg-background focus-within:border-ring focus-within:ring-ring/50 flex h-10 min-w-0 items-center gap-2 rounded-full border px-3 focus-within:ring-[3px] @max-[19rem]/tv:h-9 @max-[19rem]/tv:gap-1.5 @max-[19rem]/tv:px-2 @lg/tv:w-60",
              !shortGuide && "@min-[64rem]/tv:w-80",
            )}
          >
            <Search aria-hidden="true" className="text-muted-foreground size-4 shrink-0" />
            <input
              type="search"
              maxLength={SEARCH_MAX_CHARS}
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              aria-label={t("web.tv.search.label")}
              placeholder={
                narrowSearch ? t("web.shell.sidebar.search") : t("web.tv.search.placeholder")
              }
              title={t("web.tv.search.placeholder")}
              className="placeholder:text-muted-foreground min-w-0 flex-1 bg-transparent text-base outline-none placeholder-shown:text-ellipsis md:text-sm @max-[19rem]/tv:text-sm [&::-webkit-search-cancel-button]:hidden"
            />
            {search ? (
              <button
                type="button"
                aria-label={t("web.tv.search.clear")}
                onClick={() => setSearch("")}
                className="text-muted-foreground hover:text-foreground focus-visible:ring-ring tv-touch -me-1 rounded-full p-1 outline-none focus-visible:ring-2"
              >
                <X aria-hidden="true" className="size-4" />
              </button>
            ) : null}
          </div>
          <div
            role="group"
            aria-label={t("web.tv.view.label")}
            className="border-border bg-surface flex min-w-0 rounded-full border p-1 @lg/tv:max-w-[65%]"
          >
            {viewButton("on-now", t("web.tv.view.onNow"), LayoutGrid)}
            {viewButton("grid", t("web.tv.view.fullGuide"), Rows3)}
          </div>
          {shortGuide && (
            <Button
              type="button"
              variant={favoritesOnly || chosenName || kind ? "default" : "secondary"}
              className="ms-auto max-w-[27%] rounded-full"
              aria-expanded={showFilters}
              aria-label={t("web.tv.guide.filterLabel")}
              onClick={() => setShowFilters((current) => !current)}
            >
              <Funnel aria-hidden="true" />
              <span className="truncate">
                {[
                  chosenName || (favoritesOnly && t("web.tv.guide.favorites")),
                  kind && t(`web.tv.kind.${kind}`),
                ]
                  .filter(Boolean)
                  .join(" · ") || t("web.tv.guide.all")}
              </span>
            </Button>
          )}
        </div>
      </div>

      {(!shortGuide || showFilters) && (
        <div className="flex min-w-0 flex-wrap items-center gap-2 @max-[19rem]/tv:gap-1 @max-[14rem]/tv:gap-0.5">
          <div
            role="group"
            aria-label={t("web.tv.guide.filterLabel")}
            className={cn(
              "me-auto flex min-w-0 flex-wrap items-center gap-1.5",
              view === "on-now" && "@max-[30rem]/tv:basis-full",
            )}
          >
            <button
              type="button"
              // Every channel: no collection, no favorites and no group.
              aria-pressed={!favoritesOnly && !collectionId && !group && !kind}
              onClick={() => setFilter({ everyGroup: true })}
              className={chipClass(!favoritesOnly && !collectionId && !group && !kind)}
            >
              {t("web.tv.guide.all")}
              {count(channelCount)}
            </button>
            <button
              type="button"
              aria-pressed={favoritesOnly}
              onClick={() => setFilter({ favorites: true })}
              className={chipClass(favoritesOnly)}
            >
              <Star
                aria-hidden="true"
                className="size-4 shrink-0 @max-[14rem]/tv:hidden"
                fill={favoritesOnly ? "currentColor" : "none"}
              />
              {t("web.tv.guide.favorites")}
              {count(favoriteCount)}
            </button>
          </div>
          <ProgramTypeFilter
            value={kind}
            onChange={chooseKind}
            className={cn(chipClass(kind !== undefined), "shrink-0")}
          />
          {/* The name opens the picker again. The cross clears the group. */}
          {chosenName !== undefined ? (
            <span
              data-testid="group-chip"
              className={cn(chipClass(true), "max-w-full min-w-0 gap-0 p-0")}
            >
              <button
                type="button"
                data-groups-control=""
                aria-haspopup="dialog"
                onClick={() => setGroupsOpen(true)}
                className="focus-visible:ring-ring tv-touch inline-flex max-w-44 min-w-0 items-center gap-1.5 rounded-s-full py-2 ps-3 pe-1.5 outline-none focus-visible:ring-2 sm:max-w-56"
              >
                <Funnel aria-hidden="true" className="size-4 shrink-0" />
                <span dir="auto" className="truncate">
                  {chosenName}
                </span>
              </button>
              <button
                type="button"
                aria-label={t("web.tv.groups.remove", { group: chosenName })}
                onClick={() => (group ? chooseGroup(null) : setFilter({}))}
                className="focus-visible:ring-ring tv-touch rounded-e-full py-1.5 ps-1 pe-2.5 outline-none focus-visible:ring-2"
              >
                <X aria-hidden="true" className="size-3.5" />
              </button>
            </span>
          ) : groups.data?.length || collections.data?.length ? (
            // One way into the collections and the groups, however many there are; none for a
            // lineup that has neither.
            <button
              type="button"
              data-groups-control=""
              aria-haspopup="dialog"
              onClick={() => setGroupsOpen(true)}
              className={cn(chipClass(false), "max-w-full min-w-0 shrink")}
              aria-label={pickerTitle}
              title={pickerTitle}
            >
              <Funnel aria-hidden="true" className="size-4 shrink-0" />
              <span className="@max-[40rem]/tv:sr-only">{pickerTitle}</span>
            </button>
          ) : null}
          {activeCollection ? (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={setCollectionHidden.isPending}
              title={t("web.tv.guide.hideCollection")}
              onClick={hideActiveCollection}
            >
              <EyeOff aria-hidden="true" />
              <span className="@max-[64rem]/tv:sr-only">{t("web.tv.guide.hideCollection")}</span>
            </Button>
          ) : null}
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="tv-touch @max-[19rem]/tv:has-[>svg]:px-1.5 @max-[14rem]/tv:has-[>svg]:px-1"
            title={t("web.tv.collections.manage")}
            onClick={() => setCollectionsOpen(true)}
          >
            <FolderCog aria-hidden="true" />
            <span className="@max-[64rem]/tv:sr-only">{t("web.tv.collections.manage")}</span>
          </Button>
          {view === "on-now" ? (
            <div
              role="group"
              aria-label={t("web.tv.onNow.layout.label")}
              className="border-border bg-surface flex min-w-0 flex-wrap rounded-full border p-0.5 @max-[30rem]/tv:ms-auto"
            >
              {layoutButton("cards", t("web.tv.onNow.layout.cards"), LayoutGrid)}
              {layoutButton("shelves", t("web.tv.onNow.layout.shelves"), GalleryHorizontalEnd)}
              {layoutButton("list", t("web.tv.onNow.layout.list"), List)}
            </div>
          ) : null}
        </div>
      )}

      {view === "on-now" ? (
        <OnNowView
          // Another set of channels, or another layout picked, starts from its
          // first screenful. The layout a first visit gets is known only once
          // the lineup is counted: that is not another layout, and the view
          // is not made again for it (its first read would be stopped and sent
          // again).
          key={`${collectionId ?? ""}:${favoritesOnly}:${groupKey(group ?? "")}:${pickedLayout ?? "auto"}`}
          filter={filter}
          timeZone={timeZone}
          layout={layout}
          layoutPending={layoutPending}
          // A read of the collections that failed is no shelves, not shelves never known.
          collections={collections.data ?? (collections.isError ? [] : undefined)}
          onShowAll={setFilter}
          onClearSearch={() => setSearch("")}
          onAllKinds={() => chooseKind(undefined)}
          onAllGroups={() => chooseGroup(null)}
          onDisabled={onDisabled}
        />
      ) : (
        <FullGuideView
          short={shortGuide}
          filter={filter}
          timeZone={timeZone}
          onAllKinds={() => chooseKind(undefined)}
          onAllGroups={() => chooseGroup(null)}
          onClearSearch={() => setSearch("")}
          target={target}
          onTargetLeft={() => setSearchParams((previous) => withoutTarget(previous))}
          onDisabled={onDisabled}
        />
      )}

      <TimeZoneDialog
        open={timeZoneOpen}
        onOpenChange={setTimeZoneOpen}
        chosen={chosenTimeZone}
        timeZone={timeZone}
        nowMs={nowMs}
      />
      <GroupsDialog
        open={groupsOpen}
        onOpenChange={setGroupsOpen}
        groups={groups.data ?? []}
        value={group ?? null}
        onChoose={choosePick}
        collections={pickerCollections}
        collection={collectionId ?? null}
        onChooseCollection={(id) => setFilter({ collection: id })}
      />
      <CollectionsDialog
        open={collectionsOpen}
        onOpenChange={setCollectionsOpen}
        onHidden={(id) => {
          if (id === collectionId) setFilter({});
        }}
      />
    </div>
  );
}
