import { useEffect, useId, useMemo, useState } from "react";
import { Link } from "react-router";
import { Info, Lock, Pencil } from "lucide-react";

import { MDBListBrowser } from "@/components/CollectionTemplateGallery/MDBListBrowser";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useUserCollectionTemplates } from "@/hooks/queries/userCollectionImports";
import { useCollectionTemplates } from "@/lib/collectionTemplates";
import {
  allMyLibrariesLabel,
  changeLink,
  chartSetWhenMade,
  linkChangesAtNextSync,
  listDecides,
  listDecidesItems,
  mdblistLinkLabel,
  mdblistLinkInvalid,
  pasteTmdbListLink,
  personalScheduleLocked,
  syncedCaption,
  syncedHeading,
  syncedOff,
  tmdbListHelp,
  tmdbListLinkLabel,
  youDecide,
  ineligibleLibrariesLine,
  youDecideItems,
} from "@/lib/collections/copy";
import type {
  CollectionDraft,
  CollectionView,
  ListDraft,
  ScopeKind,
} from "@/lib/collections/scope";
import { SERVER_SCOPE } from "@/lib/collections/scope";
import {
  applyPick,
  chartPick,
  cleanMDBListLink,
  eligibleLibraryKinds,
  isMDBListLink,
  linkPick,
  orderAfterLinkChange,
  popularPicks,
  savedListMediaKind,
  shownLink,
  TAB_OF_SOURCE,
  type ImportSource,
  type SyncedDraft,
  type SyncedList,
  type SyncedPick,
  type SyncedTab,
} from "@/lib/collections/synced";
import { chartSummary } from "@/lib/collections/tmdbSources";
import { isValidTMDBListURL } from "@/lib/tmdbList";

import { syncedSourceLabel } from "@/lib/collections/types";

import { FranchiseIdField } from "../fields/FranchiseIdField";
import { LibrariesLine } from "../fields/LibrariesLine";
import { MDBListOrderField } from "../fields/MDBListOrderField";
import { OrderBlock } from "../fields/OrderBlock";
import { ScheduleField } from "../fields/ScheduleField";
import { SourceCard } from "../fields/SourceCard";
import { TMDBChartField } from "../fields/TMDBChartField";
import { TMDBListURLField } from "../TMDBListURLField";
import { LockedSourceSummary } from "./LockedSourceSummary";
import { SyncFailedCallout, SyncStatusBlock } from "./SyncStatusBlock";
import { useMDBListLinkNeedsKey } from "@/hooks/queries/mdblistLinkCheck";
import { useAppLanguage, useT } from "@/i18n";

/** A link, not text: the same in every language. */
const MDBLIST_LINK_PLACEHOLDER = "https://mdblist.com/lists/…";
const TAB_ORDER: readonly SyncedTab[] = ["mdblist", "tmdb_chart", "tmdb_list"];

interface LibraryOption {
  id: number;
  name: string;
  type?: string;
}

/** Whether a library can hold the list's titles; mixed and untyped libraries hold anything. */
function fits(library: LibraryOption, kinds: readonly string[] | undefined) {
  return !kinds || !library.type || library.type === "mixed" || kinds.includes(library.type);
}

/** The ticked libraries that can hold titles of `kinds`; unknown ids stay. */
function fittingLibraryIds(
  libraryIds: number[],
  libraries: readonly LibraryOption[],
  kinds: readonly string[] | undefined,
) {
  return libraryIds.filter((libraryId) => {
    const library = libraries.find((entry) => entry.id === libraryId);
    return !library || fits(library, kinds);
  });
}

/** Synced lists get their genre and franchise sets from Starter packs. */
function StarterPacksNote() {
  const t = useT();
  return (
    <>
      {t("web.collections.syncedList.starterPacksNote", {
        link: (chunks) => (
          <Link
            to={`${SERVER_SCOPE.paths.list()}?dialog=starter-packs`}
            className="text-foreground font-medium underline underline-offset-4"
          >
            {chunks}
          </Link>
        ),
      })}
    </>
  );
}

/**
 * A new Synced list: the list it follows, picked from MDBList (search,
 * popular picks or a pasted link), a TMDB chart or a TMDB list link. Tabs
 * follow the scope's `import_sources`. A pick fills the draft's details only
 * where they haven't been changed by hand.
 */
function NewListContents({
  scopeKind,
  draft,
  onChange,
  libraries,
  capabilities,
  initialTab,
}: PanelBase & { draft: CollectionDraft & { synced: SyncedDraft }; initialTab?: SyncedTab }) {
  const t = useT();
  const id = useId();
  const isServer = scopeKind === "server";
  const adminTemplates = useCollectionTemplates(isServer);
  const personalTemplates = useUserCollectionTemplates(!isServer);
  const catalog = (isServer ? adminTemplates : personalTemplates).data;
  const importSources = useMemo(() => capabilities?.import_sources ?? [], [capabilities]);
  const picks = useMemo(
    () => popularPicks(catalog?.categories ?? [], importSources),
    [catalog, importSources],
  );
  const tabs = TAB_ORDER.filter((tab) =>
    importSources.some((source) => TAB_OF_SOURCE[source as ImportSource] === tab),
  );
  const [tab, setTab] = useState<SyncedTab>();
  const opening = initialTab && tabs.includes(initialTab) ? initialTab : tabs[0];
  const activeTab = tab && tabs.includes(tab) ? tab : opening;

  const { synced } = draft;
  const list = synced.list;
  const linkNeedsKey = useMDBListLinkNeedsKey(
    synced.mdblistLink,
    isServer && activeTab === "mdblist" && Boolean(capabilities?.mdblist_link_check),
  );
  const kinds = eligibleLibraryKinds(list?.mediaKind);
  const offered = libraries.filter((library) => fits(library, kinds));
  const left = libraries.filter((library) => !fits(library, kinds)).map((library) => library.name);
  const only = list?.mediaKind === "movie" || list?.mediaKind === "tv" ? list.mediaKind : null;

  /** Follows `pick`; libraries that can't hold its titles are unticked. */
  function follow(
    pick: SyncedPick,
    links: Partial<Pick<SyncedDraft, "mdblistLink" | "tmdbListLink" | "mdblistOrder">>,
  ) {
    const pickKinds = eligibleLibraryKinds(pick.list?.mediaKind);
    onChange((current) => {
      const applied = applyPick(current, pick);
      return {
        ...applied,
        libraryIds: fittingLibraryIds(applied.libraryIds, libraries, pickKinds),
        synced: { ...applied.synced!, ...links },
      };
    });
  }

  function onMDBListLink(raw: string) {
    const url = cleanMDBListLink(raw);
    const next: SyncedList | null = isMDBListLink(url)
      ? { source: "mdblist", url, mediaKind: "mixed" }
      : null;
    follow(linkPick(next), {
      mdblistLink: raw,
      mdblistOrder: orderAfterLinkChange(followedMDBList(), raw, synced.mdblistOrder),
    });
  }

  /** The MDBList link followed now: as typed, which keeps its query, or the picked list's. */
  function followedMDBList() {
    return synced.mdblistLink || (list?.source === "mdblist" ? list.url : "");
  }

  function onTMDBListLink(raw: string) {
    const next: SyncedList | null = isValidTMDBListURL(raw)
      ? { source: "tmdb_list", url: raw.trim(), mediaKind: "mixed" }
      : null;
    follow(linkPick(next), { tmdbListLink: raw });
  }

  const templates = picks.flatMap((group) => group.templates);
  const updateSynced = (fields: Partial<SyncedDraft>) =>
    onChange((current) => ({ ...current, synced: { ...current.synced!, ...fields } }));

  return (
    <>
      {activeTab ? (
        <Tabs value={activeTab} onValueChange={(next) => setTab(next as SyncedTab)}>
          <TabsList
            aria-label={t("web.collections.syncedList.sourceTabs")}
            className="h-11 w-full sm:w-fit"
          >
            {tabs.map((entry) => (
              <TabsTrigger key={entry} value={entry} className="px-3.5">
                {syncedSourceLabel(entry)}
              </TabsTrigger>
            ))}
          </TabsList>
          <TabsContent value="mdblist" className="mt-3">
            <MDBListBrowser
              scopeKind={scopeKind}
              picks={picks}
              searchEnabled={capabilities?.mdblist_search ?? false}
              accountListsEnabled={capabilities?.mdblist_account_lists ?? false}
              connectForAccountLists={capabilities?.mdblist_account_lists_connectable ?? false}
              selectedId={list?.pickId}
              onPick={(pick) =>
                follow(pick, {
                  mdblistLink: "",
                  tmdbListLink: "",
                  // A picked list keeps the order chosen for the same list, else starts on
                  // the order its link asks for, ranking by default.
                  mdblistOrder:
                    pick.list?.source === "mdblist"
                      ? orderAfterLinkChange(followedMDBList(), pick.list.url, synced.mdblistOrder)
                      : "rank",
                })
              }
              link={synced.mdblistLink}
              onLinkChange={onMDBListLink}
              linkNeedsKey={linkNeedsKey}
            />
            {list?.source === "mdblist" ? (
              <div className="mt-4">
                <MDBListOrderField
                  value={synced.mdblistOrder}
                  onChange={(mdblistOrder) => updateSynced({ mdblistOrder })}
                />
              </div>
            ) : null}
          </TabsContent>
          <TabsContent value="tmdb_chart" className="mt-3">
            <TMDBChartField
              note={isServer ? <StarterPacksNote /> : undefined}
              chart={list?.source === "tmdb_chart" ? list.chart : null}
              onChart={(chart) =>
                follow(chartPick(chart, templates, scopeKind), {
                  mdblistLink: "",
                  tmdbListLink: "",
                })
              }
            />
          </TabsContent>
          <TabsContent value="tmdb_list" className="mt-3">
            <TMDBListURLField
              id={`${id}-tmdb-list`}
              label={pasteTmdbListLink()}
              help={tmdbListHelp()}
              value={synced.tmdbListLink}
              onChange={onTMDBListLink}
            />
          </TabsContent>
        </Tabs>
      ) : capabilities ? (
        <p className="bg-muted/60 flex items-start gap-2.5 rounded-xl px-3 py-2.5 text-[0.8125rem]">
          <Info aria-hidden className="text-muted-foreground mt-0.5 size-4 shrink-0" />
          {syncedOff()}
        </p>
      ) : (
        <Skeleton aria-hidden className="h-11 rounded-xl" />
      )}

      <ListSettings
        isServer={isServer}
        draft={draft}
        onChange={onChange}
        libraries={offered}
        librariesNote={only && left.length > 0 ? ineligibleLibrariesLine(only, left) : undefined}
        limit={synced.limit}
        onLimitChange={(limit) => updateSynced({ limit })}
        schedule={synced.schedule}
        onScheduleChange={(schedule) => updateSynced({ schedule })}
        timeZone={capabilities?.schedule_time_zone}
      />
    </>
  );
}

/** Where a list's titles go, how they're ordered, and when it syncs: the end of both modes. */
function ListSettings({
  isServer,
  draft,
  onChange,
  libraries,
  librariesNote,
  eligibleKinds,
  limit,
  onLimitChange,
  schedule,
  onScheduleChange,
  scheduleLocked,
  scheduleLockedReason,
  timeZone,
}: {
  isServer: boolean;
  draft: CollectionDraft;
  onChange: (update: (draft: CollectionDraft) => CollectionDraft) => void;
  libraries: readonly LibraryOption[];
  librariesNote?: string;
  eligibleKinds?: string[];
  limit: number | undefined;
  onLimitChange: (limit: number | undefined) => void;
  schedule: string;
  onScheduleChange: (schedule: string) => void;
  scheduleLocked?: boolean;
  /** Why the schedule can't change, once that's known. */
  scheduleLockedReason?: string;
  timeZone?: { utc_offset: string; name?: string };
}) {
  const t = useT();
  const id = useId();
  return (
    <>
      <div className="border-border/70 border-t pt-4">
        <LibrariesLine
          lead={t("web.collections.syncedList.matchInto")}
          libraries={[...libraries]}
          value={draft.libraryIds}
          allLabel={isServer ? undefined : allMyLibrariesLabel()}
          eligibleKinds={eligibleKinds}
          ineligibleReason={
            eligibleKinds
              ? t("web.collections.syncedList.onlyKind", { kind: eligibleKinds[0]! })
              : undefined
          }
          onChange={(libraryIds) => onChange((current) => ({ ...current, libraryIds }))}
          warning={
            librariesNote ? (
              <p className="text-muted-foreground text-[0.8125rem]">{librariesNote}</p>
            ) : null
          }
        />
      </div>

      <OrderBlock
        mode="synced"
        sortConfig={draft.rawSortConfig}
        limit={limit}
        allowPersonalized={!isServer}
        onSortChange={(rawSortConfig) => onChange((current) => ({ ...current, rawSortConfig }))}
        onLimitChange={onLimitChange}
      />

      <section aria-labelledby={`${id}-sync`} className="border-border/70 grid gap-3 border-t pt-4">
        <h3 id={`${id}-sync`} className="text-[0.90625rem] font-semibold">
          {t("web.collections.syncedList.syncHeading")}
        </h3>
        {isServer ? (
          <ScheduleField
            scope="server"
            value={schedule}
            timeZone={timeZone}
            disabled={scheduleLocked}
            onChange={onScheduleChange}
          />
        ) : (
          <ScheduleField
            scope="personal"
            value={schedule}
            disabled={scheduleLocked}
            onChange={onScheduleChange}
          />
        )}
        {scheduleLockedReason ? (
          <p className="text-muted-foreground flex items-center gap-1.5 text-[0.8125rem]">
            <Lock aria-hidden className="size-3.5 shrink-0" />
            {scheduleLockedReason}
          </p>
        ) : null}
      </section>
    </>
  );
}

/** A list followed by its link: the link, and Change link to paste another. */
function LinkSource({
  source,
  link,
  onChange,
}: {
  source: "mdblist" | "tmdb_list";
  link: string;
  onChange: (link: string) => void;
}) {
  useAppLanguage();
  const id = useId();
  const [changing, setChanging] = useState(false);
  const fieldId = `${id}-${source === "tmdb_list" ? "tmdb-list" : "mdblist"}`;
  // Change link moves focus into the field it opens.
  useEffect(() => {
    if (changing) document.getElementById(fieldId)?.focus();
  }, [changing, fieldId]);
  if (!changing) {
    return (
      <SourceCard
        title={syncedSourceLabel(source)}
        detail={shownLink(link)}
        action={changeLink()}
        onChange={() => setChanging(true)}
      />
    );
  }
  if (source === "tmdb_list") {
    return (
      <TMDBListURLField
        id={fieldId}
        label={tmdbListLinkLabel()}
        help={linkChangesAtNextSync()}
        value={link}
        onChange={onChange}
      />
    );
  }
  const invalid = link.trim() !== "" && !isMDBListLink(cleanMDBListLink(link));
  return (
    <div className="grid gap-2">
      <Label htmlFor={fieldId}>{mdblistLinkLabel()}</Label>
      <Input
        dir="ltr"
        id={fieldId}
        value={link}
        placeholder={MDBLIST_LINK_PLACEHOLDER}
        aria-invalid={invalid || undefined}
        aria-describedby={`${id}-mdblist-help`}
        onChange={(event) => onChange(event.target.value)}
      />
      <p
        id={`${id}-mdblist-help`}
        className={invalid ? "text-destructive text-xs" : "text-muted-foreground text-xs"}
      >
        {invalid ? mdblistLinkInvalid() : linkChangesAtNextSync()}
      </p>
    </div>
  );
}

/**
 * A server TMDB list or chart: what it follows, and Change to pick another
 * chart or paste a list link.
 */
function TMDBSource({
  list,
  onChange,
}: {
  list: ListDraft;
  onChange: (fields: Partial<ListDraft>) => void;
}) {
  const t = useT();
  const id = useId();
  const [changing, setChanging] = useState(false);
  const isList = list.source === "tmdb_list";
  // Change moves focus to the chosen tab of what it opens.
  useEffect(() => {
    if (!changing) return;
    document
      .getElementById(`${id}-tabs`)
      ?.querySelector<HTMLElement>('[aria-selected="true"]')
      ?.focus();
  }, [changing, id]);
  if (!changing) {
    let detail = shownLink(list.link);
    if (!isList) detail = list.chart ? chartSummary(list.chart) : "";
    return (
      <SourceCard
        title={syncedSourceLabel(list.source)}
        detail={detail}
        action={isList ? changeLink() : t("web.collections.syncedList.changeChart")}
        onChange={() => setChanging(true)}
      />
    );
  }
  return (
    <Tabs
      value={isList ? "tmdb_list" : "tmdb_chart"}
      onValueChange={(next) => onChange({ source: next as "tmdb_chart" | "tmdb_list" })}
    >
      <TabsList
        id={`${id}-tabs`}
        aria-label={t("web.collections.syncedList.sourceTabs")}
        className="h-11 w-full sm:w-fit"
      >
        <TabsTrigger value="tmdb_chart" className="px-3.5">
          {syncedSourceLabel("tmdb_chart")}
        </TabsTrigger>
        <TabsTrigger value="tmdb_list" className="px-3.5">
          {syncedSourceLabel("tmdb_list")}
        </TabsTrigger>
      </TabsList>
      <TabsContent value="tmdb_chart" className="mt-3">
        <TMDBChartField
          note={<StarterPacksNote />}
          chart={list.chart ?? null}
          onChart={(chart) => onChange({ chart })}
        />
      </TabsContent>
      <TabsContent value="tmdb_list" className="mt-3">
        <TMDBListURLField
          id={`${id}-tmdb-list`}
          label={tmdbListLinkLabel()}
          help={linkChangesAtNextSync()}
          value={list.link}
          onChange={(link) => onChange({ link })}
        />
      </TabsContent>
    </Tabs>
  );
}

/** A source a profile can't change, as text: "TMDB chart: Trending movies, this week". */
function FixedSource({ list }: { list: ListDraft }) {
  const t = useT();
  const what =
    list.source === "tmdb_chart" && list.chart
      ? t("web.collections.syncedList.fixedChart", {
          source: syncedSourceLabel("tmdb_chart"),
          chart: chartSummary(list.chart),
        })
      : syncedSourceLabel(list.source);
  return (
    <div className="flex flex-wrap items-baseline gap-x-6 gap-y-1 text-[0.84375rem]">
      <span className="text-muted-foreground">{t("web.collections.syncedList.follows")}</span>
      <span className="font-medium">{what}</span>
      <span className="text-muted-foreground flex items-center gap-1 text-[0.78125rem]">
        <Lock aria-hidden className="size-3.5" />
        {chartSetWhenMade()}
      </span>
    </div>
  );
}

/** What a saved list's PATCH can change about the list it follows, per source. */
function SavedSource({
  isServer,
  list,
  name,
  onChange,
}: {
  isServer: boolean;
  list: ListDraft;
  name: string;
  onChange: (fields: Partial<ListDraft>) => void;
}) {
  switch (list.source) {
    case "mdblist":
      return (
        <>
          <LinkSource
            source="mdblist"
            link={list.link}
            onChange={(link) =>
              onChange({
                link,
                mdblistOrder: orderAfterLinkChange(
                  list.link,
                  link,
                  list.mdblistOrder,
                  list.storedLink,
                ),
              })
            }
          />
          <MDBListOrderField
            value={list.mdblistOrder}
            onChange={(mdblistOrder) => onChange({ mdblistOrder })}
          />
        </>
      );
    case "tmdb_list":
    case "tmdb_chart":
      if (isServer) return <TMDBSource list={list} onChange={onChange} />;
      return list.source === "tmdb_list" ? (
        <LinkSource source="tmdb_list" link={list.link} onChange={(link) => onChange({ link })} />
      ) : (
        <FixedSource list={list} />
      );
    case "tmdb_franchise":
      return isServer ? (
        <FranchiseIdField
          value={list.franchiseId}
          name={name}
          onChange={(franchiseId) => onChange({ franchiseId })}
        />
      ) : (
        <FixedSource list={list} />
      );
    case "tmdb_discover":
      return <LockedSourceSummary config={list.stored} />;
  }
}

/**
 * What the list controls and what the editor controls, side by side. Discover
 * lists say this in their locked summary instead.
 */
function WhoDecides({ scheduleEditable }: { scheduleEditable: boolean }) {
  useAppLanguage();
  const id = useId();
  const groups = [
    { key: "list", icon: Lock, title: listDecides(), items: listDecidesItems() },
    { key: "you", icon: Pencil, title: youDecide(), items: youDecideItems(scheduleEditable) },
  ];
  return (
    <div className="grid gap-2.5 sm:grid-cols-2">
      {groups.map(({ key, icon: Icon, title, items }) => (
        <div key={key} className="bg-accent/55 rounded-xl px-3.5 py-3">
          <p
            id={`${id}-${key}`}
            className="mb-1.5 flex items-center gap-2 text-[0.8125rem] font-semibold"
          >
            <Icon aria-hidden className="text-muted-foreground size-3.5" />
            {title}
          </p>
          <ul
            aria-labelledby={`${id}-${key}`}
            className="text-muted-foreground grid gap-0.5 text-[0.78125rem]"
          >
            {items.map((item) => (
              <li key={item}>{item}</li>
            ))}
          </ul>
        </div>
      ))}
    </div>
  );
}

/** A saved list's sync state and Sync now, as the editor tracks them. */
export interface SavedListSync {
  view: CollectionView;
  syncing: boolean;
  /** Titles the last sync run here skipped. */
  skipped?: number;
  /** Unsaved changes to what the sync reads: Sync now waits for Save. */
  saveFirst?: boolean;
  onSyncNow?: () => void;
  /** Counts Discards; each puts the source card back. */
  discards?: number;
}

/**
 * A saved Synced list: a failed sync at the top, the sync status strip, the
 * list it follows (a link, a chart, a TMDB collection ID, or a locked summary
 * for Discover lists), then its libraries, order and schedule.
 */
function SavedListContents({
  scopeKind,
  draft,
  onChange,
  libraries,
  capabilities,
  saved,
}: PanelBase & { draft: CollectionDraft & { list: ListDraft }; saved: SavedListSync }) {
  useAppLanguage();
  const isServer = scopeKind === "server";
  const { list } = draft;
  const { view, syncing } = saved;
  const sync = view.sync ?? { status: "", message: "", schedule: "" };
  const mediaKind = savedListMediaKind(list);
  const kinds = eligibleLibraryKinds(mediaKind);
  const only = mediaKind === "movie" || mediaKind === "tv" ? mediaKind : null;
  const left = libraries.filter((library) => !fits(library, kinds)).map((library) => library.name);
  const chosen = libraries.filter((library) => draft.libraryIds.includes(library.id));
  // A profile's schedule stays put until the server says it may change.
  const scheduleLockedReason =
    !isServer && capabilities?.sync_schedule_editable === false
      ? personalScheduleLocked()
      : undefined;
  const scheduleLocked = !isServer && !capabilities?.sync_schedule_editable;
  // A new source unticks libraries that can't hold its titles, as on create.
  const updateList = (fields: Partial<ListDraft>) =>
    onChange((current) => {
      const next = { ...current.list!, ...fields };
      if (!("chart" in fields || "source" in fields)) return { ...current, list: next };
      const nextKinds = eligibleLibraryKinds(savedListMediaKind(next));
      return {
        ...current,
        list: next,
        libraryIds: fittingLibraryIds(current.libraryIds, libraries, nextKinds),
      };
    });
  return (
    <>
      {(sync.status === "failed" || sync.reason) && !syncing ? (
        <SyncFailedCallout
          sync={sync}
          itemCount={view.itemCount}
          syncing={syncing}
          saveFirst={saved.saveFirst}
          onSyncNow={saved.onSyncNow}
        />
      ) : null}
      <SyncStatusBlock
        sync={sync}
        itemCount={view.itemCount}
        syncing={syncing}
        skipped={saved.skipped}
        libraryNames={chosen.map((library) => library.name)}
        canSync={Boolean(saved.onSyncNow)}
      />
      <SavedSource
        key={saved.discards}
        isServer={isServer}
        list={list}
        name={view.name}
        onChange={updateList}
      />
      {list.source === "tmdb_discover" ? null : <WhoDecides scheduleEditable={!scheduleLocked} />}
      <ListSettings
        // Discard puts back the settings' own state too, such as an open custom schedule.
        key={`settings-${saved.discards ?? 0}`}
        isServer={isServer}
        draft={draft}
        onChange={onChange}
        libraries={libraries}
        librariesNote={only && left.length > 0 ? ineligibleLibrariesLine(only, left) : undefined}
        eligibleKinds={kinds}
        limit={list.limit}
        onLimitChange={(limit) => updateList({ limit })}
        schedule={list.schedule}
        onScheduleChange={(schedule) => updateList({ schedule })}
        scheduleLocked={scheduleLocked}
        scheduleLockedReason={scheduleLockedReason}
        timeZone={capabilities?.schedule_time_zone}
      />
    </>
  );
}

interface PanelBase {
  scopeKind: ScopeKind;
  onChange: (update: (draft: CollectionDraft) => CollectionDraft) => void;
  libraries: readonly LibraryOption[];
  capabilities?: {
    import_sources: readonly string[];
    mdblist_search: boolean;
    mdblist_account_lists?: boolean;
    mdblist_account_lists_connectable?: boolean;
    mdblist_link_check?: boolean;
    schedule_time_zone?: { utc_offset: string; name?: string };
    sync_schedule_editable?: boolean;
  };
}

export type SyncedListPanelProps = PanelBase &
  (
    | { draft: CollectionDraft & { synced: SyncedDraft }; initialTab?: SyncedTab; saved?: never }
    | { draft: CollectionDraft & { list: ListDraft }; saved: SavedListSync }
  );

/**
 * A Synced list's Contents, "The list it follows". A new list picks its
 * source here; a saved one shows its sync status and what it follows, as far
 * as its source can change. Both end with the libraries it matches into, its
 * order and its sync schedule.
 */
export function SyncedListPanel(props: SyncedListPanelProps) {
  useAppLanguage();
  const id = useId();
  return (
    <section
      aria-labelledby={`${id}-heading`}
      className="surface-panel grid content-start gap-5 rounded-[22px] p-5 sm:p-6"
    >
      <div>
        <h2 id={`${id}-heading`} className="text-[1.0625rem] font-semibold">
          {syncedHeading()}
        </h2>
        <p className="text-muted-foreground mt-1 text-[0.84375rem]">{syncedCaption()}</p>
      </div>
      {props.saved ? <SavedListContents {...props} /> : <NewListContents {...props} />}
    </section>
  );
}
