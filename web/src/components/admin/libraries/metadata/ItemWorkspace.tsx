// The Edit Metadata workspace for one movie or series: details, seasons and
// episodes, artwork and locks, rendered inside ItemMetadataDialog.
import { useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { ImageIcon, Lock, RefreshCw, Unlock } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import {
  fetchCatalogSeasonEpisodes,
  prefetchCatalogItemDetail,
  useCatalogItemDetail,
  useCatalogSeasonEpisodes,
  useCatalogSeriesSeasons,
} from "@/hooks/queries/catalogRead";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import EditMetadataDialog, {
  EditMetadataPanel,
  type SectionRequest,
} from "@/components/EditMetadataDialog";
import { FIELD_IMAGES, FIELD_STILL, type Section } from "@/components/EditMetadataDialog.form";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { ArtworkOverview, SlotLockToggle } from "./ArtworkOverview";
import { numberText, useT } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import { cn } from "@/lib/utils";

// Between the facts of a title or episode line.
const SEPARATOR = "·";

// Content fades in when it replaces its placeholder.
const FADE_IN = "animate-in fade-in duration-300 motion-reduce:animate-none";

interface SeasonSectionRequest extends SectionRequest {
  season: number;
}

type WorkspaceTab = "details" | "seasons" | "artwork";

export function ItemWorkspace({
  id,
  closeButton,
  initialSeason,
  openSeasonEditor = false,
  initialEpisodeId,
}: {
  id: string;
  /** Dialog close control rendered flush in the hero's top-end corner. */
  closeButton?: ReactNode;
  /** Opens on this season of a series, as Edit Metadata on a season page does. */
  initialSeason?: number;
  /** With initialSeason, also opens that season's editor. */
  openSeasonEditor?: boolean;
  /** With initialSeason, also opens this episode's editor. */
  initialEpisodeId?: string;
}) {
  const t = useT();
  const { data: item, isLoading } = useCatalogItemDetail(id);
  const [tab, setTab] = useState<WorkspaceTab>(initialSeason === undefined ? "details" : "seasons");
  // Load Artwork lazily on first visit, then keep it mounted so a chosen image survives tab switches.
  const [artworkVisited, setArtworkVisited] = useState(false);
  const [seasonParam, setSeasonParam] = useState<string | null>(
    initialSeason === undefined ? null : String(initialSeason),
  );
  // Image search and upload are administrator operations; a curator edits
  // text and locks only.
  const canEditImages = useIsActingAdmin();
  // The episode to open once; closing its editor spends it, so coming back
  // to its season later does not open it again.
  const [pendingEpisode, setPendingEpisode] = useState(initialEpisodeId);
  const onSeasonChange = (n: number) => setSeasonParam(String(n));
  // Each request object opens a section once; editors stay mounted across tabs.
  const [seasonRequest, setSeasonRequest] = useState<SeasonSectionRequest | undefined>(
    openSeasonEditor && initialSeason !== undefined
      ? { season: initialSeason, section: "general" }
      : undefined,
  );

  if (isLoading) {
    return (
      <div className="relative flex min-h-0 flex-1 flex-col p-5 sm:p-6">
        {closeButton && <div className="absolute end-4 top-4">{closeButton}</div>}
        <WorkspaceSkeleton />
      </div>
    );
  }
  // A failed background refetch keeps the cached title on screen.
  if (!item) {
    return (
      <div className="relative flex min-h-0 flex-1 flex-col p-5 sm:p-6">
        {closeButton && <div className="absolute end-4 top-4">{closeButton}</div>}
        <div className="text-muted-foreground flex flex-1 items-center justify-center p-8 text-sm">
          {t("web.admin.metadata.loadFailed")}
        </div>
      </div>
    );
  }

  const isSeries = item.type === "series";
  const handleTabChange = (next: string) => {
    const value = next as WorkspaceTab;
    setTab(value);
    if (value === "artwork") setArtworkVisited(true);
  };

  return (
    <div className={cn("flex min-h-0 flex-1 flex-col", FADE_IN)}>
      <Tabs
        value={tab}
        onValueChange={handleTabChange}
        className="flex min-h-0 flex-1 flex-col gap-0"
      >
        <ItemHero
          item={item}
          closeButton={closeButton}
          tabs={
            <TabsList
              variant="line"
              className="relative w-full justify-start gap-2 overflow-x-auto bg-transparent px-4 sm:px-6"
            >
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
          }
        />

        <TabsContent
          value="details"
          forceMount
          className="flex min-h-0 flex-1 flex-col data-[state=inactive]:hidden"
        >
          <EditMetadataPanel item={item} flush hideImages />
        </TabsContent>

        {isSeries && (
          <TabsContent
            value="seasons"
            forceMount
            className="min-h-0 flex-1 overflow-y-auto p-4 data-[state=inactive]:hidden sm:p-6"
          >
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

        <TabsContent
          value="artwork"
          forceMount
          className="flex min-h-0 flex-1 flex-col data-[state=inactive]:hidden"
        >
          {(artworkVisited || tab === "artwork") && (
            <ArtworkOverview item={item} canEditImages={canEditImages} />
          )}
        </TabsContent>
      </Tabs>
    </div>
  );
}

function ItemHero({
  item,
  closeButton,
  tabs,
}: {
  item: ItemDetail;
  closeButton?: ReactNode;
  tabs: ReactNode;
}) {
  const t = useT();
  const refresh = useRefreshItemMetadata();
  const locked = item.locked_fields?.length ?? 0;
  const typeLabel = t(
    item.type === "series" ? "web.admin.metadata.type.show" : "web.admin.metadata.type.movie",
  );
  return (
    <section className="border-border/60 bg-card @container/hero relative shrink-0 border-b">
      <div className="pointer-events-none absolute inset-0 overflow-hidden" aria-hidden>
        {item.backdrop_url ? (
          <img src={item.backdrop_url} alt="" className="h-full w-full object-cover opacity-25" />
        ) : null}
        <div className="from-card via-card/85 to-card/45 absolute inset-0 bg-gradient-to-r" />
      </div>
      <div className="relative flex items-center gap-3.5 px-4 pt-4 pb-2.5 sm:gap-4 sm:px-6">
        <div className="bg-muted border-border/50 aspect-[2/3] w-12 shrink-0 overflow-hidden rounded-md border shadow-md sm:w-14">
          <ArtworkImg src={item.poster_url} lazy={false} className="h-full w-full object-cover" />
        </div>
        <div className="min-w-0 flex-1">
          <h2 className="truncate text-lg font-semibold tracking-tight sm:text-xl">{item.title}</h2>
          <div className="text-muted-foreground mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs sm:text-sm">
            <span className="whitespace-nowrap">{typeLabel}</span>
            {item.year ? (
              <span className="whitespace-nowrap">
                {SEPARATOR} {item.year}
              </span>
            ) : null}
            {item.status === "unmatched" ? (
              <span className="bg-warning/15 text-warning rounded px-1.5 py-0.5 text-xs font-semibold whitespace-nowrap">
                {t("web.admin.metadata.unmatched")}
              </span>
            ) : null}
            <span className="inline-flex items-center gap-1 whitespace-nowrap">
              <span aria-hidden>{SEPARATOR}</span>
              {locked > 0 ? (
                <span className="inline-flex items-center gap-1 font-medium text-amber-600 dark:text-amber-400">
                  <Lock className="size-3" aria-hidden />
                  {t("web.admin.metadata.lockedFields", { count: numberText(locked) })}
                </span>
              ) : (
                <>
                  <Unlock className="size-3" aria-hidden /> {t("web.admin.metadata.noLocks")}
                </>
              )}
            </span>
          </div>
        </div>
        <div className="flex shrink-0 items-center justify-end gap-1.5 self-start">
          <Button
            variant="outline"
            size="sm"
            aria-label={t("web.admin.metadata.refresh")}
            title={t("web.admin.metadata.refresh")}
            disabled={refresh.isPending}
            onClick={() => refresh.mutate({ item, mode: "quick" })}
          >
            <RefreshCw className={cn("size-3.5", refresh.isPending && "animate-spin")} />
            <span className="hidden @xl/hero:inline">{t("web.admin.metadata.refresh")}</span>
          </Button>
          {closeButton}
        </div>
      </div>
      {tabs}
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
    <div className="@container/seasons space-y-5">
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
              className="group w-24 shrink-0 text-start sm:w-28"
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
    <div className={cn("space-y-4", FADE_IN)}>
      <section className="bg-muted/20 border-border/60 flex flex-col gap-3 rounded-xl border px-4 py-3 @xl/seasons:flex-row @xl/seasons:items-center @xl/seasons:justify-between">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
            <h3 className="text-base font-semibold">{season.title}</h3>
            <div className="text-muted-foreground flex flex-wrap items-center gap-x-1.5 text-xs">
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
                  <span className="inline-flex items-center gap-1 font-medium text-amber-600 dark:text-amber-400">
                    <Lock className="size-3" aria-hidden />
                    {t("web.admin.metadata.lockedFields", { count: numberText(locked) })}
                  </span>
                </>
              )}
            </div>
          </div>
          {season.overview ? (
            <p className="text-muted-foreground mt-1.5 line-clamp-2 max-w-prose text-sm">
              {season.overview}
            </p>
          ) : null}
        </div>
        <div className="flex shrink-0 flex-wrap gap-2">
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
    <div className="flex flex-1 flex-col space-y-4" aria-busy>
      <Skeleton className="h-[104px] w-full shrink-0 rounded-xl" />
      <Skeleton className="w-full flex-1 rounded-xl" />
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
            className="bg-muted/20 border-border/60 overflow-hidden rounded-xl border"
          >
            <div className="flex flex-col gap-3 p-3 @lg/seasons:flex-row @lg/seasons:items-start @lg/seasons:gap-4">
              <div className="bg-muted relative aspect-video w-full shrink-0 overflow-hidden rounded-md @lg/seasons:w-48 @3xl/seasons:w-56">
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
