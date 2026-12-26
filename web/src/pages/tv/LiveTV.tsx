import { useSidebarImmersion } from "@/lib/sidebarImmersion";
import { useCallback, useDeferredValue, useEffect, useMemo, useRef, useState } from "react";
import { Navigate, useLocation, useMatch, useSearchParams } from "react-router";
import {
  EyeOff,
  FolderCog,
  Plus,
  SlidersHorizontal,
  GalleryHorizontalEnd,
  Funnel,
  Star,
  LayoutGrid,
  List,
  Rows3,
  Search,
  X,
} from "lucide-react";
import { useAddressSearch } from "@/hooks/useAddressSearch";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useTVGroups } from "@/hooks/queries/tvGroups";
import { groupKey, sameGroup } from "@/lib/tv/groups";
import { GroupsDialog } from "./GroupsDialog";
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
import { LazyPersonalChannelDialog } from "@/components/tv/LazyPersonalChannelDialog";
import {
  ChannelActionsContext,
  useChannelVisibility,
  useGuideNotice,
  useRefreshChannels,
} from "@/components/tv/useChannelActions";
import { CollectionsDialog } from "@/components/tv/CollectionsDialog";
import { TimeZoneDialog } from "@/components/tv/TimeZoneDialog";
import { Button } from "@/components/ui/button";
import { useLiveTVAvailable, useTVListCount, useTVProfileId } from "@/hooks/queries/tv";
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
  readGuideView,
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
import { useGuideFilters, withoutTarget } from "./useGuideFilters";
import { OnNowView } from "./OnNowView";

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
  const { pathname, state, key } = useLocation();
  // An incoming link may have no profile in history. Only its first viewer inherits it.
  const [entry, setEntry] = useState({ key, profileId });
  if (entry.key !== key || (!entry.profileId && profileId)) setEntry({ key, profileId });
  const madeFor = (state as WatchEntryState | null)?.profile ?? entry.profileId;

  if (madeFor && profileId && madeFor !== profileId)
    return <Navigate to={pathname} replace state={{ profile: profileId }} />;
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
  // One page per profile: another profile in this tab starts from its own choices.
  return (
    <DockedChannelContext.Provider value={tunedId}>
      <WatchEntryContext.Provider value={watchEntry}>
        <LiveTVPage key={profileId ?? ""} profileId={profileId} capability={capability} />
      </WatchEntryContext.Provider>
    </DockedChannelContext.Provider>
  );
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
  capability,
}: {
  /** The profile whose page this is; what it remembers is read and written under it. */
  profileId: string | null;
  capability: ReturnType<typeof useLiveTVAvailable>;
}) {
  const t = useT();
  const { personal, channelVisibility, refetch: onDisabled } = capability;
  const includePersonal = personal?.can_read === true;
  const canCreate = personal?.can_create === true;
  const manage = channelVisibility || includePersonal;
  const notice = useGuideNotice();
  const visibility = useChannelVisibility(notice);
  const refresh = useRefreshChannels();
  const [editor, setEditor] = useState<{ id?: string }>();
  const [waitingFor, setWaitingFor] = useState<string>();
  const [saved, setSaved] = useState<{ id?: string; seq: number }>();
  const page = useRef<HTMLDivElement>(null);
  // Returning to All can involve a new block read, or a shelf below the fold.
  // A later user action wins over focusing the new row.
  useEffect(() => {
    const root = page.current;
    const id = saved?.id;
    if (!root || !id) return;
    const stop = () => setSaved((current) => (current?.id === id ? { seq: current.seq } : current));
    const focus = () => {
      if (document.querySelector('[role="dialog"][data-state="open"]')) return;
      const key = CSS.escape(id);
      const target = root.querySelector<HTMLElement>(
        `[data-saved-channel="${key}"] a[href], [data-guide-id="channel:${key}"]`,
      );
      if (!target) return;
      target.focus();
      stop();
    };
    const observer = new MutationObserver(focus);
    observer.observe(root, { childList: true, subtree: true });
    const frame = requestAnimationFrame(focus);
    document.addEventListener("pointerdown", stop);
    document.addEventListener("keydown", stop);
    return () => {
      observer.disconnect();
      cancelAnimationFrame(frame);
      document.removeEventListener("pointerdown", stop);
      document.removeEventListener("keydown", stop);
    };
  }, [saved]);
  const openEditor = useCallback((id?: string) => {
    setWaitingFor(undefined);
    setEditor({ id });
  }, []);
  const actions = useMemo(
    () => ({
      edit: canCreate ? openEditor : undefined,
      visibility: channelVisibility ? visibility : undefined,
    }),
    [canCreate, channelVisibility, openEditor, visibility],
  );
  // The day and the time come from plain helpers; follow language changes.
  useAppLanguage();
  const {
    searchParams,
    setSearchParams,
    collectionId,
    favoritesOnly,
    personalOnly,
    group,
    collections,
    setFilter,
    activeCollection,
    hideActiveCollection,
    hidingCollection,
    chooseGroup,
    choosePick,
    kind,
    chooseKind,
  } = useGuideFilters(profileId, includePersonal, notice);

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
  const { timeZone, chosen: chosenTimeZone } = useTVTimeZone();
  const [collectionsOpen, setCollectionsOpen] = useState(false);
  const [timeZoneOpen, setTimeZoneOpen] = useState(false);

  const channelReady = useCallback(
    (id: string) => {
      if (id !== waitingFor || !collectionsOpen || editor) return;
      setWaitingFor(undefined);
      setCollectionsOpen(false);
      setFilter({ everyGroup: true, clearSearch: true });
      setSaved((previous) => ({ id, seq: (previous?.seq ?? 0) + 1 }));
      void refresh();
    },
    [collectionsOpen, editor, refresh, setFilter, waitingFor],
  );
  const groups = useTVGroups();
  const [groupsOpen, setGroupsOpen] = useState(false);
  // An administrator can leave the sources' groups out: only collections are picked from then.
  const pickerTitle = t(
    groups.data?.length === 0 ? "web.tv.picker.collections" : "web.tv.picker.title",
  );
  // The name as the list writes it, where the address wrote it another way.
  const groupName =
    groups.data?.find((candidate) => sameGroup(candidate.name, group))?.name ?? group;
  const filter = {
    collectionId,
    favoritesOnly,
    group,
    kind,
    search: deferredSearch,
    personalOnly,
    includePersonal,
    channelVisibility,
  };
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

  const content = (
    <div
      ref={page}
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
        {manage && (
          <div className="flex min-w-0 flex-wrap items-center gap-1">
            {canCreate && (
              <Button
                type="button"
                variant="secondary"
                size="sm"
                className="tv-touch rounded-full"
                title={t("web.tv.personal.new")}
                onClick={() => openEditor()}
              >
                <Plus aria-hidden />
                <span className="@max-[34rem]/tv:sr-only">{t("web.tv.personal.new")}</span>
              </Button>
            )}
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="tv-touch rounded-full"
              title={t("web.tv.personal.manage")}
              onClick={() => setCollectionsOpen(true)}
            >
              <SlidersHorizontal aria-hidden />
              <span className="@max-[26rem]/tv:sr-only">{t("web.tv.personal.manage")}</span>
            </Button>
          </div>
        )}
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
              variant={
                favoritesOnly || personalOnly || chosenName || kind ? "default" : "secondary"
              }
              className="ms-auto max-w-[27%] rounded-full"
              aria-expanded={showFilters}
              aria-label={t("web.tv.guide.filterLabel")}
              onClick={() => setShowFilters((current) => !current)}
            >
              <Funnel aria-hidden="true" />
              <span className="truncate">
                {[
                  chosenName ||
                    (favoritesOnly && t("web.tv.guide.favorites")) ||
                    (personalOnly && t("web.tv.personal.mine")),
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
              aria-pressed={!favoritesOnly && !personalOnly && !collectionId && !group && !kind}
              onClick={() => setFilter({ everyGroup: true })}
              className={chipClass(
                !favoritesOnly && !personalOnly && !collectionId && !group && !kind,
              )}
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
            {includePersonal && (
              <button
                type="button"
                aria-pressed={personalOnly}
                className={chipClass(personalOnly)}
                onClick={() => setFilter({ personal: true })}
              >
                {t("web.tv.personal.mine")}
              </button>
            )}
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
              disabled={hidingCollection}
              title={t("web.tv.guide.hideCollection")}
              onClick={hideActiveCollection}
            >
              <EyeOff aria-hidden="true" />
              <span className="@max-[64rem]/tv:sr-only">{t("web.tv.guide.hideCollection")}</span>
            </Button>
          ) : null}
          {!manage && (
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
          )}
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
          key={`${saved?.seq ?? 0}:${personalOnly}:${collectionId ?? ""}:${favoritesOnly}:${groupKey(group ?? "")}:${pickedLayout ?? "auto"}`}
          filter={filter}
          savedId={saved?.id}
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
          key={saved?.seq}
          savedId={saved?.id}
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
        onOpenChange={(open) => {
          setCollectionsOpen(open);
          if (!open) setWaitingFor(undefined);
        }}
        visibility={channelVisibility}
        personal={includePersonal}
        onNew={canCreate ? () => openEditor() : undefined}
        waitingFor={waitingFor}
        onReady={channelReady}
        onLeave={() => setWaitingFor(undefined)}
        onHidden={(id) => {
          if (id === collectionId) setFilter({});
        }}
      />
      {editor && (
        <LazyPersonalChannelDialog
          channelId={editor.id}
          onClose={() => setEditor(undefined)}
          onSaved={(id) => {
            if (!notice.active.current) return;
            setEditor(undefined);
            setWaitingFor(id);
            setCollectionsOpen(true);
            void refresh();
          }}
        />
      )}
    </div>
  );
  return <ChannelActionsContext.Provider value={actions}>{content}</ChannelActionsContext.Provider>;
}
