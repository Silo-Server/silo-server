// The editor for one movie or series: details, seasons and episodes, artwork
// and locks. The Metadata Manager page and the item page's Edit Metadata
// dialog both show it.
import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";
import { ArrowLeft, ExternalLink, ImageIcon, Lock, RefreshCw, Unlock } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import {
  fetchCatalogSeasonEpisodes,
  prefetchCatalogItemDetail,
  useCatalogItemDetail,
  useCatalogSeasonEpisodes,
  useCatalogSeriesSeasons,
} from "@/hooks/queries/catalogRead";
import {
  useItemImageWritePending,
  useItemMetadataSavePending,
  useRefreshItemMetadata,
  useUpdateItemMetadata,
} from "@/hooks/queries/items";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import EditMetadataDialog, {
  EditMetadataPanel,
  type SectionRequest,
} from "@/components/EditMetadataDialog";
import {
  FIELD_BACKDROP,
  FIELD_IMAGES,
  FIELD_LOGO,
  FIELD_POSTER,
  FIELD_STILL,
  type Section,
} from "@/components/EditMetadataDialog.form";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { numberText, useT } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import { cn } from "@/lib/utils";

// Between the facts of a title or episode line.
export const SEPARATOR = "·";

// Content fades in when it replaces its placeholder.
const FADE_IN = "animate-in fade-in duration-300 motion-reduce:animate-none";

// A kept tab stays mounted while hidden, so its editors keep unsaved edits.
const KEPT_TAB = "pt-4 data-[state=inactive]:hidden";

interface SeasonSectionRequest extends SectionRequest {
  season: number;
}

type WorkspaceTab = "details" | "seasons" | "artwork";

export function ItemWorkspace({
  id,
  seasonParam: seasonParamProp,
  onSeasonChange: onSeasonChangeProp,
  onBack,
  inDialog = false,
  initialSeason,
  openSeasonEditor = false,
  initialEpisodeId,
}: {
  id: string;
  /** The chosen season; without it the workspace keeps its own. */
  seasonParam?: string | null;
  onSeasonChange?: (n: number) => void;
  /** Back to the list, at phone width. */
  onBack?: () => void;
  /** Shown over the title's own page, so it drops the link to that page. */
  inDialog?: boolean;
  /** Opens on this season of a series, as Edit Metadata on a season page does. */
  initialSeason?: number;
  /** With initialSeason, also opens that season's editor. */
  openSeasonEditor?: boolean;
  /** With initialSeason, also opens this episode's editor. */
  initialEpisodeId?: string;
}) {
  const t = useT();
  const { data: item, isLoading, isError } = useCatalogItemDetail(id);
  const [tab, setTab] = useState<WorkspaceTab>(initialSeason === undefined ? "details" : "seasons");
  const [ownSeason, setOwnSeason] = useState<string | null>(
    initialSeason === undefined ? null : String(initialSeason),
  );
  // Image search and upload are administrator operations; a curator edits
  // text and locks only, as in the item page's editor.
  const canEditImages = useIsActingAdmin();
  // The episode to open once; closing its editor spends it, so coming back
  // to its season later does not open it again.
  const [pendingEpisode, setPendingEpisode] = useState(initialEpisodeId);
  const seasonParam = onSeasonChangeProp ? (seasonParamProp ?? null) : ownSeason;
  const onSeasonChange = onSeasonChangeProp ?? ((n: number) => setOwnSeason(String(n)));
  // Each request object opens a section once; editors stay mounted across tabs.
  const [detailsRequest, setDetailsRequest] = useState<SectionRequest | undefined>(undefined);
  const [seasonRequest, setSeasonRequest] = useState<SeasonSectionRequest | undefined>(
    openSeasonEditor && initialSeason !== undefined
      ? { season: initialSeason, section: "general" }
      : undefined,
  );

  if (isLoading) {
    return <WorkspaceSkeleton />;
  }
  if (isError || !item) {
    return (
      <div className="bg-card border-border/60 text-muted-foreground rounded-xl border p-8 text-sm">
        {t("web.admin.metadata.loadFailed")}
      </div>
    );
  }

  const isSeries = item.type === "series";
  return (
    <div className={cn("space-y-4", FADE_IN)}>
      {onBack && (
        <Button variant="ghost" size="sm" className="lg:hidden" onClick={onBack}>
          <ArrowLeft className="me-1 size-4" aria-hidden /> {t("web.admin.metadata.back")}
        </Button>
      )}
      <ItemHero item={item} showTitleLink={!inDialog} />
      <Tabs value={tab} onValueChange={(v) => setTab(v as WorkspaceTab)}>
        <TabsList variant="line" className="border-border w-full justify-start border-b">
          <TabsTrigger value="details" className="flex-none">
            {t("web.admin.metadata.tab.details")}
          </TabsTrigger>
          {isSeries && (
            <TabsTrigger value="seasons" className="flex-none">
              {t("web.admin.metadata.tab.seasons")}
            </TabsTrigger>
          )}
          <TabsTrigger value="artwork" className="flex-none">
            {t("web.admin.metadata.tab.artwork")}
          </TabsTrigger>
        </TabsList>
        <TabsContent value="details" forceMount className={KEPT_TAB}>
          <EditMetadataPanel item={item} sectionRequest={detailsRequest} />
        </TabsContent>
        {isSeries && (
          <TabsContent value="seasons" forceMount className={KEPT_TAB}>
            <SeasonsEditor
              seriesId={item.content_id}
              seasonParam={seasonParam}
              onSeasonChange={onSeasonChange}
              seasonRequest={seasonRequest}
              onSeasonRequestDone={() => setSeasonRequest(undefined)}
              seriesImagesLocked={item.locked_fields?.includes(FIELD_IMAGES) ?? false}
              initialEpisodeId={pendingEpisode}
              onInitialEpisodeDone={() => setPendingEpisode(undefined)}
              canEditImages={canEditImages}
            />
          </TabsContent>
        )}
        <TabsContent value="artwork" className="pt-4">
          <ArtworkOverview
            item={item}
            onEditItemArtwork={
              canEditImages
                ? () => {
                    setDetailsRequest({ section: "images" });
                    setTab("details");
                  }
                : undefined
            }
            onEditSeasonArtwork={
              canEditImages
                ? (n) => {
                    onSeasonChange(n);
                    setSeasonRequest({ season: n, section: "images" });
                    setTab("seasons");
                  }
                : undefined
            }
          />
        </TabsContent>
      </Tabs>
    </div>
  );
}

function ItemHero({ item, showTitleLink }: { item: ItemDetail; showTitleLink: boolean }) {
  const t = useT();
  const refresh = useRefreshItemMetadata();
  const locked = item.locked_fields?.length ?? 0;
  const typeLabel = t(
    item.type === "series" ? "web.admin.metadata.type.show" : "web.admin.metadata.type.movie",
  );
  return (
    <section className="border-border/60 bg-card relative overflow-hidden rounded-xl border">
      {item.backdrop_url ? (
        <img
          src={item.backdrop_url}
          alt=""
          className="absolute inset-0 h-full w-full object-cover opacity-30"
          aria-hidden
        />
      ) : null}
      <div className="from-card via-card/85 to-card/40 absolute inset-0 bg-gradient-to-r" />
      <div className="relative flex gap-4 p-4 sm:gap-5 sm:p-5">
        <div className="bg-muted aspect-[2/3] w-20 shrink-0 overflow-hidden rounded-lg shadow-lg sm:w-24">
          <ArtworkImg src={item.poster_url} lazy={false} className="h-full w-full object-cover" />
        </div>
        <div className="flex min-w-0 flex-1 flex-col justify-between gap-3">
          <div className="min-w-0">
            <h2 className="text-xl font-semibold tracking-tight text-balance sm:text-2xl">
              {item.title}
            </h2>
            <div className="text-muted-foreground mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
              <span>{typeLabel}</span>
              {item.year ? (
                <span>
                  {SEPARATOR} {item.year}
                </span>
              ) : null}
              {item.status === "unmatched" ? (
                <span className="bg-warning/15 text-warning rounded px-1.5 py-0.5 text-xs font-semibold">
                  {t("web.admin.metadata.unmatched")}
                </span>
              ) : null}
              <span className="inline-flex items-center gap-1">
                {SEPARATOR}
                {locked > 0 ? (
                  <>
                    <Lock className="size-3 text-amber-500" aria-hidden />
                    {t("web.admin.metadata.lockedFields", { count: numberText(locked) })}
                  </>
                ) : (
                  <>
                    <Unlock className="size-3" aria-hidden /> {t("web.admin.metadata.noLocks")}
                  </>
                )}
              </span>
            </div>
          </div>
          <div className="flex flex-wrap gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={refresh.isPending}
              onClick={() => refresh.mutate({ item, mode: "quick" })}
            >
              <RefreshCw className={cn("me-1 size-3.5", refresh.isPending && "animate-spin")} />
              {t("web.admin.metadata.refresh")}
            </Button>
            {showTitleLink && (
              <Button variant="outline" size="sm" asChild>
                <Link to={`/item/${encodeURIComponent(item.content_id)}`}>
                  <ExternalLink className="me-1 size-3.5" /> {t("web.admin.metadata.openTitle")}
                </Link>
              </Button>
            )}
          </div>
        </div>
      </div>
    </section>
  );
}

function SeasonsEditor({
  seriesId,
  seasonParam,
  onSeasonChange,
  seasonRequest,
  onSeasonRequestDone,
  seriesImagesLocked,
  initialEpisodeId,
  onInitialEpisodeDone,
  canEditImages,
}: {
  seriesId: string;
  seasonParam: string | null;
  onSeasonChange: (n: number) => void;
  seasonRequest?: SeasonSectionRequest;
  /** The season editor a request opened has closed: don't open it again. */
  onSeasonRequestDone: () => void;
  seriesImagesLocked: boolean;
  initialEpisodeId?: string;
  onInitialEpisodeDone?: () => void;
  canEditImages: boolean;
}) {
  const t = useT();
  const { data, isLoading } = useCatalogSeriesSeasons(seriesId);
  const queryClient = useQueryClient();
  // Hovering a season loads it, so choosing it shows its editor at once.
  const prefetchSeason = (s: { content_id: string; season_number: number }) => {
    void prefetchCatalogItemDetail(queryClient, s.content_id);
    void queryClient.prefetchQuery({
      queryKey: catalogKeys.seasonEpisodes(seriesId, s.season_number),
      queryFn: ({ signal }) =>
        fetchCatalogSeasonEpisodes(seriesId, s.season_number, undefined, { signal }),
    });
  };
  const seasons = data?.seasons ?? [];
  const selectedNum =
    seasonParam !== null && seasons.some((s) => s.season_number === Number(seasonParam))
      ? Number(seasonParam)
      : (seasons.find((s) => s.season_number > 0) ?? seasons[0])?.season_number;

  if (isLoading) return <SeasonSkeleton withStrip />;
  if (seasons.length === 0)
    return <p className="text-muted-foreground text-sm">{t("web.admin.metadata.noSeasons")}</p>;

  return (
    <div className="space-y-5">
      <div className="-mx-1.5 flex gap-3 overflow-x-auto px-1.5 pt-1.5 pb-2">
        {seasons.map((s) => {
          const active = s.season_number === selectedNum;
          return (
            <button
              key={s.content_id}
              type="button"
              onClick={() => onSeasonChange(s.season_number)}
              onPointerEnter={() => prefetchSeason(s)}
              onFocus={() => prefetchSeason(s)}
              aria-pressed={active}
              className="group w-24 shrink-0 text-start"
            >
              <div
                className={cn(
                  "bg-muted aspect-[2/3] overflow-hidden rounded-lg ring-2 ring-offset-2 ring-offset-[var(--background)] transition",
                  active ? "ring-foreground" : "group-hover:ring-border ring-transparent",
                )}
              >
                <ArtworkImg src={s.poster_url} className="h-full w-full object-cover" />
              </div>
              <div
                className={cn(
                  "mt-1.5 truncate text-xs font-medium",
                  active ? "text-foreground" : "text-muted-foreground",
                )}
              >
                {s.title}
              </div>
              <div className="text-muted-foreground text-[0.6875rem]">
                {t("web.admin.metadata.episodeCount", { count: numberText(s.episode_count) })}
              </div>
            </button>
          );
        })}
      </div>

      {seasons
        .filter((s) => s.season_number === selectedNum)
        .map((s) => (
          <SeasonBlock
            key={s.content_id}
            seriesId={seriesId}
            contentId={s.content_id}
            seasonNum={s.season_number}
            sectionRequest={seasonRequest?.season === s.season_number ? seasonRequest : undefined}
            onSectionRequestDone={onSeasonRequestDone}
            seriesImagesLocked={seriesImagesLocked}
            initialEpisodeId={initialEpisodeId}
            onInitialEpisodeDone={onInitialEpisodeDone}
            canEditImages={canEditImages}
          />
        ))}
    </div>
  );
}

// A season's summary and its episodes, shown together once both have loaded so
// the page fills in once instead of in pieces. The season's own editor opens in
// a dialog, as an episode's does, so the episodes stay in view.
function SeasonBlock({
  seriesId,
  contentId,
  seasonNum,
  sectionRequest,
  onSectionRequestDone,
  seriesImagesLocked,
  initialEpisodeId,
  onInitialEpisodeDone,
  canEditImages,
}: {
  seriesId: string;
  contentId: string;
  seasonNum: number;
  sectionRequest?: SectionRequest;
  onSectionRequestDone: () => void;
  seriesImagesLocked: boolean;
  initialEpisodeId?: string;
  onInitialEpisodeDone?: () => void;
  canEditImages: boolean;
}) {
  const t = useT();
  const { data: season } = useCatalogItemDetail(contentId);
  const episodes = useCatalogSeasonEpisodes(seriesId, seasonNum);
  // A request opens this season's editor: the Artwork tab's Change, or Edit
  // Metadata on the season's page. It may arrive with the block's first
  // render, when choosing it also switched seasons.
  const [editing, setEditing] = useState<{ request?: SectionRequest } | null>(
    sectionRequest ? { request: sectionRequest } : null,
  );
  const [seenRequest, setSeenRequest] = useState(sectionRequest);
  if (sectionRequest !== seenRequest) {
    setSeenRequest(sectionRequest);
    if (sectionRequest) setEditing({ request: sectionRequest });
  }
  if (!season || episodes.isLoading) return <SeasonSkeleton />;
  const locked = season.locked_fields?.length ?? 0;
  return (
    <div className={cn("space-y-5", FADE_IN)}>
      <section className="bg-card border-border/60 flex gap-4 rounded-xl border p-4">
        <div className="bg-muted aspect-[2/3] w-16 shrink-0 overflow-hidden rounded-md sm:w-20">
          <ArtworkImg src={season.poster_url} className="h-full w-full object-cover" />
        </div>
        <div className="min-w-0 flex-1">
          <h3 className="text-base font-semibold">{season.title}</h3>
          <div className="text-muted-foreground mt-0.5 flex flex-wrap items-center gap-x-1.5 text-xs">
            {season.air_date ? (
              <>
                <span>{formatDate(season.air_date, "medium")}</span>
                <span aria-hidden>{SEPARATOR}</span>
              </>
            ) : null}
            <span>
              {t("web.admin.metadata.episodeCount", {
                count: numberText(episodes.data?.episodes.length ?? 0),
              })}
            </span>
            {locked > 0 && (
              <>
                <span aria-hidden>{SEPARATOR}</span>
                <span className="inline-flex items-center gap-1">
                  <Lock className="size-3 text-amber-500" aria-hidden />
                  {t("web.admin.metadata.lockedFields", { count: numberText(locked) })}
                </span>
              </>
            )}
          </div>
          <p className="text-muted-foreground mt-2 line-clamp-2 max-w-prose text-sm">
            {season.overview || t("web.admin.metadata.noOverview")}
          </p>
          <div className="mt-3 flex flex-wrap gap-2">
            <Button size="sm" variant="outline" onClick={() => setEditing({})}>
              {t("web.admin.metadata.editSeason")}
            </Button>
            {canEditImages && (
              <Button
                size="sm"
                variant="outline"
                onClick={() => setEditing({ request: { section: "images" } })}
              >
                <ImageIcon className="me-1 size-3.5" aria-hidden />
                {t("web.admin.metadata.changeArtwork")}
              </Button>
            )}
          </div>
        </div>
      </section>
      {editing && (
        <EditMetadataDialog
          item={season}
          open
          onOpenChange={(open) => {
            if (open) return;
            if (editing.request) onSectionRequestDone();
            setEditing(null);
          }}
          sectionRequest={editing.request}
        />
      )}
      <EpisodeList
        seriesId={seriesId}
        seasonNum={seasonNum}
        seriesImagesLocked={seriesImagesLocked}
        initialEpisodeId={initialEpisodeId}
        onInitialEpisodeDone={onInitialEpisodeDone}
        canEditImages={canEditImages}
      />
    </div>
  );
}

// Placeholders shaped like what they stand in for, so the content that
// replaces them does not move the page.
function WorkspaceSkeleton() {
  return (
    <div className="space-y-4" aria-busy>
      <Skeleton className="h-[148px] w-full rounded-xl sm:h-[164px]" />
      <Skeleton className="h-9 w-72 rounded-md" />
      <Skeleton className="h-[480px] w-full rounded-xl" />
    </div>
  );
}

function SeasonSkeleton({ withStrip = false }: { withStrip?: boolean }) {
  return (
    <div className="space-y-5" aria-busy>
      {withStrip && (
        <div className="flex gap-3 pt-1.5">
          {Array.from({ length: 3 }, (_, i) => (
            <Skeleton key={i} className="aspect-[2/3] w-24 rounded-lg" />
          ))}
        </div>
      )}
      <Skeleton className="h-[140px] w-full rounded-xl sm:h-[156px]" />
      {Array.from({ length: 3 }, (_, i) => (
        <Skeleton key={i} className="h-[110px] w-full rounded-xl" />
      ))}
    </div>
  );
}

function EpisodeList({
  seriesId,
  seasonNum,
  seriesImagesLocked,
  initialEpisodeId,
  onInitialEpisodeDone,
  canEditImages,
}: {
  seriesId: string;
  seasonNum: number;
  seriesImagesLocked: boolean;
  /** Opens this episode's editor on mount, for Edit Metadata on its page. */
  initialEpisodeId?: string;
  onInitialEpisodeDone?: () => void;
  canEditImages: boolean;
}) {
  const t = useT();
  const queryClient = useQueryClient();
  const { data } = useCatalogSeasonEpisodes(seriesId, seasonNum);
  // The episode being edited, in a dialog so the list doesn't shift. Episodes
  // opened once show their still lock; only they load their detail.
  const [editing, setEditing] = useState<{ id: string; request?: SectionRequest } | null>(
    initialEpisodeId ? { id: initialEpisodeId } : null,
  );
  const [opened, setOpened] = useState<string[]>(initialEpisodeId ? [initialEpisodeId] : []);
  const episodes = data?.episodes ?? [];
  const edit = (id: string, section?: Section) => {
    setEditing({ id, request: section ? { section } : undefined });
    if (!opened.includes(id)) setOpened([...opened, id]);
  };
  // Hovering a row loads the episode, so its editor opens without a wait.
  const prefetch = (id: string) => void prefetchCatalogItemDetail(queryClient, id);

  return (
    <section className="space-y-2">
      <h3 className="text-muted-foreground px-1 text-xs font-semibold tracking-wide uppercase">
        {t("web.admin.metadata.episodes")}
      </h3>
      <ul className="space-y-2">
        {episodes.map((ep) => (
          <li
            key={ep.content_id}
            onPointerEnter={() => prefetch(ep.content_id)}
            onFocus={() => prefetch(ep.content_id)}
            className="bg-card border-border/60 overflow-hidden rounded-xl border"
          >
            <div className="flex flex-col gap-3 p-3 sm:flex-row sm:items-start">
              <div className="bg-muted relative aspect-video w-full shrink-0 overflow-hidden rounded-md sm:w-40">
                <ArtworkImg src={ep.still_url} className="h-full w-full object-cover" />
                {opened.includes(ep.content_id) && (
                  <EpisodeStillLock
                    contentId={ep.content_id}
                    seriesImagesLocked={seriesImagesLocked}
                  />
                )}
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap gap-x-1.5 text-sm font-medium">
                  <span className="text-muted-foreground tabular-nums">
                    {t("web.admin.metadata.episodeNumber", {
                      number: numberText(ep.episode_number),
                    })}
                  </span>
                  <span aria-hidden>{SEPARATOR}</span>
                  <span>
                    {ep.title ||
                      t("web.admin.metadata.episodeFallback", {
                        number: numberText(ep.episode_number),
                      })}
                  </span>
                </div>
                <p className="text-muted-foreground mt-1 line-clamp-2 text-sm">
                  {ep.overview || t("web.admin.metadata.noOverview")}
                </p>
                <div className="mt-2.5 flex flex-wrap items-center gap-2">
                  <Button size="sm" variant="outline" onClick={() => edit(ep.content_id)}>
                    {t("web.admin.metadata.editEpisode")}
                  </Button>
                  {canEditImages && (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => edit(ep.content_id, "images")}
                    >
                      <ImageIcon className="me-1 size-3.5" aria-hidden />
                      {t("web.admin.metadata.changeStill")}
                    </Button>
                  )}
                </div>
              </div>
            </div>
          </li>
        ))}
      </ul>
      {editing && (
        <EpisodeEditDialog
          key={editing.id}
          contentId={editing.id}
          sectionRequest={editing.request}
          onClose={() => {
            if (editing.id === initialEpisodeId) onInitialEpisodeDone?.();
            setEditing(null);
          }}
        />
      )}
    </section>
  );
}

// The episode editor, the item page's Edit Metadata dialog. It opens once the
// episode has loaded, which a hover on its row usually did already.
function EpisodeEditDialog({
  contentId,
  sectionRequest,
  onClose,
}: {
  contentId: string;
  sectionRequest?: SectionRequest;
  onClose: () => void;
}) {
  const { data: episode } = useCatalogItemDetail(contentId);
  if (!episode) return null;
  return (
    <EditMetadataDialog
      item={episode}
      open
      onOpenChange={(open) => !open && onClose()}
      sectionRequest={sectionRequest}
    />
  );
}

// The still's own lock, on the episode row. A series' "Lock all artwork"
// covers it too; that lock is changed on the Artwork tab.
function EpisodeStillLock({
  contentId,
  seriesImagesLocked,
}: {
  contentId: string;
  seriesImagesLocked: boolean;
}) {
  const t = useT();
  const { data: episode } = useCatalogItemDetail(contentId);
  if (!episode) return null;
  return (
    <SlotLockToggle
      owner={episode}
      field={FIELD_STILL}
      inheritedLock={seriesImagesLocked}
      label={t("web.admin.metadata.lock.still")}
      lockedHint={t("web.admin.metadata.lock.stillLockedHint")}
      unlockedHint={t("web.admin.metadata.lock.stillUnlockedHint")}
      className="absolute end-1.5 top-1.5 bg-black/60 backdrop-blur-sm"
      stateClassName={(locked) => (locked ? "text-amber-400" : "text-white/80 hover:text-white")}
    />
  );
}

// One image's lock toggle. A save sends the whole lock list, so no toggle
// starts while another write to the row, from here or its editor, is still
// settling: two quick toggles would drop one lock.
function SlotLockToggle({
  owner,
  field,
  inheritedLock,
  label,
  lockedHint,
  unlockedHint,
  className,
  stateClassName,
}: {
  owner: ItemDetail | undefined;
  field: number;
  /** Locked by the series' or title's Images lock, changed elsewhere. */
  inheritedLock: boolean;
  label: string;
  lockedHint: string;
  unlockedHint: string;
  className?: string;
  stateClassName: (locked: boolean) => string;
}) {
  const t = useT();
  const update = useUpdateItemMetadata(owner?.content_id ?? "");
  // An image apply also writes the lock list.
  const metadataWriting = useItemMetadataSavePending(owner?.content_id ?? "");
  const imageWriting = useItemImageWritePending(owner?.content_id ?? "");
  const writing = metadataWriting || imageWriting;
  const ownLock = owner?.locked_fields?.includes(field) ?? false;
  const locked = ownLock || inheritedLock;
  return (
    <button
      type="button"
      disabled={!owner || inheritedLock || writing}
      aria-pressed={locked}
      aria-label={label}
      title={
        inheritedLock
          ? t("web.admin.metadata.lock.inheritedHint")
          : locked
            ? lockedHint
            : unlockedHint
      }
      onClick={() =>
        owner && update.mutate({ locked_fields: toggled(owner.locked_fields, field, !ownLock) })
      }
      className={cn(
        "focus-visible:ring-ring/50 inline-flex min-h-6 items-center gap-1 rounded-md px-1.5 text-[0.625rem] font-medium outline-none focus-visible:ring-[3px] disabled:cursor-not-allowed",
        className,
        stateClassName(locked),
      )}
    >
      {locked ? <Lock className="size-3" aria-hidden /> : <Unlock className="size-3" aria-hidden />}
      {locked ? t("web.admin.metadata.lock.locked") : null}
    </button>
  );
}

// Each image's own lock. FIELD_IMAGES on a movie or series still locks all of
// its artwork, including its seasons' and episodes'.
const SLOT_LOCK = {
  poster: FIELD_POSTER,
  backdrop: FIELD_BACKDROP,
  logo: FIELD_LOGO,
} as const;
type Slot = keyof typeof SLOT_LOCK;

function ArtworkOverview({
  item,
  onEditItemArtwork,
  onEditSeasonArtwork,
}: {
  item: ItemDetail;
  /** Absent for a caller who may not change artwork, only lock it. */
  onEditItemArtwork?: () => void;
  onEditSeasonArtwork?: (seasonNum: number) => void;
}) {
  const t = useT();
  const allLocked = item.locked_fields?.includes(FIELD_IMAGES) ?? false;
  const update = useUpdateItemMetadata(item.content_id);
  const metadataWriting = useItemMetadataSavePending(item.content_id);
  const imageWriting = useItemImageWritePending(item.content_id);
  const writing = metadataWriting || imageWriting;
  const { data } = useCatalogSeriesSeasons(item.type === "series" ? item.content_id : undefined);
  const seasons = data?.seasons ?? [];

  return (
    <div className="space-y-6">
      <div className="bg-card border-border/60 flex flex-wrap items-center justify-between gap-3 rounded-xl border px-4 py-3 text-sm">
        <div className="flex min-w-0 items-center gap-2">
          {allLocked ? (
            <Lock className="size-4 shrink-0 text-amber-500" aria-hidden />
          ) : (
            <Unlock className="text-muted-foreground size-4 shrink-0" aria-hidden />
          )}
          <span>
            {allLocked
              ? item.type === "series"
                ? t("web.admin.metadata.artwork.allLockedShow")
                : t("web.admin.metadata.artwork.allLocked")
              : t("web.admin.metadata.artwork.intro")}
          </span>
        </div>
        <Button
          size="sm"
          variant="outline"
          disabled={writing}
          onClick={() =>
            update.mutate({ locked_fields: toggled(item.locked_fields, FIELD_IMAGES, !allLocked) })
          }
        >
          {t(
            allLocked
              ? "web.admin.metadata.artwork.unlockAll"
              : "web.admin.metadata.artwork.lockAll",
          )}
        </Button>
      </div>

      <section>
        <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
          {t(
            item.type === "series"
              ? "web.admin.metadata.artwork.show"
              : "web.admin.metadata.artwork.movie",
          )}
        </h3>
        <div className="grid grid-cols-2 items-start gap-4 sm:grid-cols-[repeat(auto-fill,minmax(160px,1fr))]">
          {(
            [
              ["poster", t("web.admin.metadata.artwork.poster"), item.poster_url],
              ["backdrop", t("web.admin.metadata.artwork.backdrop"), item.backdrop_url],
              ["logo", t("web.admin.metadata.artwork.logo"), item.logo_url],
            ] as const
          ).map(([slot, label, src]) => (
            <ArtworkSlot
              key={slot}
              owner={item}
              slot={slot}
              label={label}
              src={src}
              inheritedLock={allLocked}
              onChange={onEditItemArtwork}
            />
          ))}
        </div>
      </section>

      {seasons.length > 0 && (
        <section>
          <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
            {t("web.admin.metadata.artwork.seasonPosters")}
          </h3>
          <div className="grid grid-cols-2 items-start gap-3 sm:grid-cols-[repeat(auto-fill,minmax(140px,1fr))]">
            {seasons.map((s) => (
              <SeasonArtworkSlot
                key={s.content_id}
                contentId={s.content_id}
                slot="poster"
                label={s.title}
                inheritedLock={allLocked}
                onChange={onEditSeasonArtwork && (() => onEditSeasonArtwork(s.season_number))}
              />
            ))}
          </div>
        </section>
      )}

      {seasons.length > 0 && (
        <section>
          <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
            {t("web.admin.metadata.artwork.seasonBackdrops")}
          </h3>
          <div className="grid grid-cols-2 items-start gap-3 sm:grid-cols-[repeat(auto-fill,minmax(200px,1fr))]">
            {seasons.map((s) => (
              <SeasonArtworkSlot
                key={s.content_id}
                contentId={s.content_id}
                slot="backdrop"
                label={s.title}
                inheritedLock={allLocked}
                onChange={onEditSeasonArtwork && (() => onEditSeasonArtwork(s.season_number))}
              />
            ))}
          </div>
        </section>
      )}
    </div>
  );
}

function toggled(fields: number[] | undefined, field: number, on: boolean): number[] {
  const set = new Set(fields ?? []);
  if (on) set.add(field);
  else set.delete(field);
  return [...set].sort((a, b) => a - b);
}

// A season's poster or backdrop, read from the season so it shows the
// season's own image and locks.
function SeasonArtworkSlot(props: {
  contentId: string;
  slot: "poster" | "backdrop";
  label: string;
  inheritedLock: boolean;
  onChange?: () => void;
}) {
  const { data: season } = useCatalogItemDetail(props.contentId);
  return (
    <ArtworkSlot
      owner={season}
      slot={props.slot}
      label={props.label}
      src={props.slot === "poster" ? season?.poster_url : season?.backdrop_url}
      inheritedLock={props.inheritedLock}
      onChange={props.onChange}
    />
  );
}

function ArtworkSlot({
  owner,
  slot,
  label,
  src,
  inheritedLock,
  onChange,
}: {
  owner: ItemDetail | undefined;
  slot: Slot;
  label: string;
  src?: string;
  inheritedLock: boolean;
  onChange?: () => void;
}) {
  const t = useT();
  const locked = inheritedLock || (owner?.locked_fields?.includes(SLOT_LOCK[slot]) ?? false);
  const wide = slot !== "poster";
  const contain = slot === "logo";
  return (
    <div
      className={cn(
        "bg-card flex min-w-0 flex-col gap-2 rounded-xl border p-2.5",
        locked ? "border-amber-500/40" : "border-border/60",
      )}
    >
      <div className="flex min-w-0 items-center justify-between gap-2">
        <span className="truncate text-xs font-medium">{label}</span>
        <SlotLockToggle
          owner={owner}
          field={SLOT_LOCK[slot]}
          inheritedLock={inheritedLock}
          label={t("web.admin.metadata.lock.slot", { name: label })}
          lockedHint={t("web.admin.metadata.lock.lockedHint")}
          unlockedHint={t("web.admin.metadata.lock.unlockedHint")}
          stateClassName={(isLocked) =>
            isLocked
              ? "text-amber-500 hover:text-amber-400"
              : "text-muted-foreground/70 hover:text-muted-foreground"
          }
        />
      </div>
      <div
        className={cn(
          "bg-muted overflow-hidden rounded-md",
          wide ? "aspect-video" : "aspect-[2/3]",
          contain &&
            "bg-[repeating-conic-gradient(var(--muted)_0_25%,transparent_0_50%)] bg-[length:16px_16px]",
        )}
      >
        {src ? (
          <ArtworkImg
            src={src}
            className={cn("h-full w-full", contain ? "object-contain p-2" : "object-cover")}
          />
        ) : (
          <div className="text-muted-foreground flex h-full items-center justify-center text-xs">
            {t("web.admin.metadata.artwork.none")}
          </div>
        )}
      </div>
      {onChange && (
        <Button size="sm" variant="outline" className="w-full" onClick={onChange}>
          {t("web.admin.metadata.artwork.change")}
        </Button>
      )}
    </div>
  );
}
