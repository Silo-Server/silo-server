// The Edit Metadata workspace for one movie or series: details, seasons and
// episodes, artwork and locks, rendered inside ItemMetadataDialog.
import { useState, type ReactNode } from "react";
import { Lock, RefreshCw, Unlock } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import { EditMetadataPanel } from "@/components/EditMetadataDialog";
import { FIELD_IMAGES } from "@/components/EditMetadataDialog.form";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { numberText, useT } from "@/i18n";
import { hasArabicScript } from "@/lib/direction";
import { cn } from "@/lib/utils";
import { ArtworkOverview } from "./ArtworkOverview";
import { SeasonsEditor, type SeasonSectionRequest } from "./ItemSeasonsTab";
import { RefreshErrorNotice } from "./metadataControls";

// Between the facts of a title line.
const SEPARATOR = "·";

// Content fades in when it replaces its placeholder.
const FADE_IN = "animate-in fade-in duration-300 motion-reduce:animate-none";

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
  const { data: item, isLoading, isError, isFetching, refetch } = useCatalogItemDetail(id);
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

  if (isLoading && !item) {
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
        <div
          role="alert"
          className="flex flex-1 flex-col items-center justify-center gap-3 p-8 text-center"
        >
          <p className="text-muted-foreground text-sm">{t("web.admin.metadata.loadFailed")}</p>
          <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>
            {t("web.admin.metadata.retry")}
          </Button>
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

        {isError && (
          <RefreshErrorNotice
            isFetching={isFetching}
            onRetry={() => void refetch()}
            className="mx-4 mt-3 sm:mx-6"
          />
        )}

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
        <div className="from-card via-card/85 to-card/45 absolute inset-0 bg-gradient-to-r rtl:bg-gradient-to-l" />
      </div>
      <div className="relative flex items-center gap-3.5 px-4 pt-4 pb-2.5 sm:gap-4 sm:px-6">
        <div className="bg-muted border-border/50 aspect-[2/3] w-12 shrink-0 overflow-hidden rounded-md border shadow-md sm:w-14">
          <ArtworkImg src={item.poster_url} lazy={false} className="h-full w-full object-cover" />
        </div>
        <div className="min-w-0 flex-1">
          <h2
            dir="auto"
            data-cursive={hasArabicScript(item.title) || undefined}
            className="bidi-text truncate text-lg font-semibold tracking-tight sm:text-xl"
          >
            {item.title}
          </h2>
          <div className="text-muted-foreground mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs sm:text-sm">
            <span className="whitespace-nowrap">{typeLabel}</span>
            {item.year ? (
              <span className="whitespace-nowrap">
                {SEPARATOR} {item.year}
              </span>
            ) : null}
            {item.status === "unmatched" ? (
              <span className="bg-warning/15 dark:text-warning-label rounded px-1.5 py-0.5 text-xs font-semibold whitespace-nowrap text-amber-800">
                {t("web.admin.metadata.unmatched")}
              </span>
            ) : null}
            <span className="inline-flex items-center gap-1 whitespace-nowrap">
              <span aria-hidden>{SEPARATOR}</span>
              {locked > 0 ? (
                <span className="inline-flex items-center gap-1 font-medium text-amber-800 dark:text-amber-300">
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
