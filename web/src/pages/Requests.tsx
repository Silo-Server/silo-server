import { RequestAppAttribution } from "@/components/RequestAppAttribution";
import { useMemo, useState, type ReactNode } from "react";
import { Navigate, useSearchParams } from "react-router";
import { Film, Info, Library, RefreshCw, Tv } from "lucide-react";
import BrandCarousel from "@/components/BrandCarousel";
import { CancelRequestDialog } from "@/components/CancelRequestDialog";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import LibraryItemLink from "@/components/LibraryItemLink";
import MediaCarousel from "@/components/MediaCarousel";
import { RequestDownloadProgress } from "@/components/RequestDownloadProgress";
import RequestPosterCard from "@/components/RequestPosterCard";
import { PluginRequests } from "@/components/requests/PluginRequests";
import { RequestSystemOffline } from "@/components/requests/RequestSystemOffline";
import { RequestSystemQueue } from "@/components/requests/RequestSystemQueue";
import { WaitingRequestsText } from "@/components/requests/WaitingRequestsText";
import { RequestStatusBadge } from "@/components/RequestStatusBadge";
import SearchBar from "@/components/SearchBar";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { Button } from "@/components/ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import type { MediaRequest, RequestDiscoverySection } from "@/api/types";
import {
  useCancelMediaRequest,
  useDiscoverGenres,
  useDiscoverNetworks,
  useDiscoverStudios,
  useMyMediaRequests,
  useRemoveFailedMediaRequest,
  useRequestDiscovery,
} from "@/hooks/queries/useRequests";
import { useRequestSystemStatus } from "@/hooks/queries/useRequestSystem";
import { useProfileRequestsAllowed } from "@/hooks/useCanRequest";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useWatchlistTitleToggle } from "@/hooks/useWatchlistTitleToggle";
import { useUICustomization } from "@/hooks/useUICustomization";
import { formatRelativeTime } from "@/lib/date";
import { formatDate } from "@/lib/datetime";
import {
  canCancelOwnRequest,
  canRemoveOwnRequest,
  formatMediaType,
  formatRequestDate,
  formatSeasonList,
  formatSeasonProgress,
  requestDetailHref,
  requestDiscoverSectionHref,
  requestDisplayState,
  requestSearchHref,
  tmdbImageURL,
  type RequestDisplayState,
} from "@/lib/mediaRequests";
import { useSectionTitle } from "@/lib/sectionTitle";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";
import { cn } from "@/lib/utils";
import { numberText, useT, type MessageKey } from "@/i18n";

type RequestTab = "discover" | "yours" | "queue";
type RequestGroupKey = "attention" | "on_the_way" | "in_library" | "cancelled";

const REQUEST_TABS = ["discover", "yours", "queue"] as const;
const PAGE_GUTTER = "px-4 sm:px-6 lg:px-10 xl:px-12";

// Grouped by what happens next: problems first, then what is still coming,
// then what has arrived. A cancelled request needs nothing, so it goes last.
const REQUEST_GROUPS: Array<{ key: RequestGroupKey; titleKey: MessageKey }> = [
  { key: "attention", titleKey: "web.requests.hub.needsAttention" },
  { key: "on_the_way", titleKey: "web.requests.hub.onTheWay" },
  { key: "in_library", titleKey: "web.requests.hub.inLibrary" },
  { key: "cancelled", titleKey: "web.requests.hub.cancelled" },
];

// A request can be cancelled until it is sent to the download automation:
// while pending, and while approved but not yet sent (canCancelOwnRequest).
const STATUS_HELP: Array<{ state: RequestDisplayState; descriptionKey: MessageKey }> = [
  { state: "pending", descriptionKey: "web.requests.hub.statusPending" },
  { state: "approved", descriptionKey: "web.requests.hub.statusApproved" },
  { state: "processing", descriptionKey: "web.requests.hub.statusProcessing" },
  { state: "partially_available", descriptionKey: "web.requests.hub.statusPartial" },
  { state: "available", descriptionKey: "web.requests.hub.statusAvailable" },
  { state: "declined", descriptionKey: "web.requests.hub.statusDeclined" },
  { state: "cancelled", descriptionKey: "web.requests.hub.statusCancelled" },
  { state: "failed", descriptionKey: "web.requests.hub.statusFailed" },
];

/**
 * The Requests hub. An old hub search URL (`/requests?q=…`) opens the app's
 * search page, where the "Request to add" section lists TMDB matches.
 */
export default function Requests() {
  const [searchParams] = useSearchParams();
  const legacyQuery = (searchParams.get("q") ?? "").trim();
  if (legacyQuery) {
    return (
      <Navigate
        to={requestSearchHref(
          legacyQuery,
          searchParams.get("type") ?? searchParams.get("media_type"),
        )}
        replace
      />
    );
  }
  return <RequestsHub />;
}

function RequestsHub() {
  const t = useT();
  useDocumentTitle(t("web.requests.title"));
  const profileRequestsAllowed = useProfileRequestsAllowed();
  const system = useRequestSystemStatus();
  // Someone who may not request can still be the one who approves.
  if (!profileRequestsAllowed && !system.data?.approves.length) return <BlockedProfileRequests />;
  return <RequestsTabs mayRequest={profileRequestsAllowed} />;
}

/**
 * The hub for a profile the household manager blocked from requests: no
 * discovery or search, only the requests this profile made (the server
 * narrows the list to them), which it may still cancel. Titles are not
 * linked, as their pages are discovery.
 */
function BlockedProfileRequests() {
  const t = useT();
  return (
    <div className="pb-10">
      <header className={cn(PAGE_GUTTER, "pt-6 pb-4")}>
        <h1 className="text-foreground text-2xl font-bold tracking-tight sm:text-3xl">
          {t("web.requests.title")}
        </h1>
        <p className="text-muted-foreground mt-1 text-sm">{t("web.requests.hub.blockedIntro")}</p>
      </header>
      <YoursTab />
    </div>
  );
}

function RequestsTabs({ mayRequest }: { mayRequest: boolean }) {
  const t = useT();
  const [searchParams, setSearchParams] = useSearchParams();
  const system = useRequestSystemStatus();
  const showQueue = (system.data?.approves.length ?? 0) > 0;
  const waiting = system.data?.waiting ?? 0;
  const requestedTab = normalizeRequestTab(searchParams.get("tab"));
  // Keep a linked queue open until the status says whose it is.
  const mayShow = {
    discover: mayRequest,
    yours: true,
    queue: showQueue || system.isLoading,
  };
  const activeTab = mayShow[requestedTab] ? requestedTab : mayRequest ? "discover" : "yours";
  // A plugin's requests load a page at a time, so their number isn't known.
  const mine = useMyMediaRequests({ limit: 100 }, { enabled: system.data?.active !== true });
  const totalMine = system.data?.active === false ? (mine.data?.length ?? 0) : 0;

  function setActiveTab(value: string) {
    const next = new URLSearchParams(searchParams);
    const tab = normalizeRequestTab(value);
    if (tab === "discover") {
      next.delete("tab");
    } else {
      next.set("tab", tab);
    }
    setSearchParams(next);
  }

  return (
    <div className="pb-10">
      <header className={cn(PAGE_GUTTER, "pt-6 pb-4")}>
        <div className="flex flex-col gap-4 sm:flex-row sm:items-end sm:justify-between">
          <div>
            <h1 className="text-foreground text-2xl font-bold tracking-tight sm:text-3xl">
              {t("web.requests.title")}
            </h1>
            <p className="text-muted-foreground mt-1 text-sm">
              {t(mayRequest ? "web.requests.hub.intro" : "web.requests.hub.blockedIntro")}
            </p>
          </div>
          {/* Search is the app's own search page, which lists titles to request. */}
          {mayRequest ? (
            <div className="w-full sm:w-72">
              <SearchBar
                placeholder={t("web.requests.hub.search")}
                buildSearchHref={(query) => requestSearchHref(query)}
              />
            </div>
          ) : null}
        </div>
      </header>
      <RequestSystemOffline status={system.data} className="mx-4 mb-4 sm:mx-6 lg:mx-10 xl:mx-12" />

      <Tabs value={activeTab} onValueChange={setActiveTab} className="gap-6">
        <div className={PAGE_GUTTER}>
          <TabsList variant="line" className="border-border w-full justify-start border-b">
            {mayRequest ? (
              <TabsTrigger value="discover" className="flex-none px-3">
                {t("web.requests.hub.discover")}
              </TabsTrigger>
            ) : null}
            <TabsTrigger value="yours" className="flex-none px-3">
              {t("web.requests.hub.yours")}
              {totalMine > 0 && (
                <span className="bg-muted/80 text-muted-foreground ms-1.5 inline-flex h-5 min-w-5 items-center justify-center rounded-full px-1.5 text-[0.625rem] font-semibold tabular-nums">
                  {totalMine}
                </span>
              )}
            </TabsTrigger>
            {showQueue ? (
              <TabsTrigger value="queue" className="flex-none px-3">
                {t("web.requests.system.queue")}
                {waiting > 0 ? (
                  <span className="bg-primary text-primary-foreground ms-1.5 inline-flex h-5 min-w-5 items-center justify-center rounded-full px-1.5 text-[0.625rem] font-semibold tabular-nums">
                    <WaitingRequestsText count={waiting} />
                  </span>
                ) : null}
              </TabsTrigger>
            ) : null}
          </TabsList>
        </div>

        <TabsContent value="discover">
          <DiscoverTab />
        </TabsContent>

        <TabsContent value="yours">
          <YoursTab onBrowse={mayRequest ? () => setActiveTab("discover") : undefined} />
        </TabsContent>

        <TabsContent value="queue">
          <div className={cn(PAGE_GUTTER, "max-w-5xl")}>
            {showQueue ? <RequestSystemQueue linkTitles={mayRequest} /> : <RequestRowsSkeleton />}
          </div>
        </TabsContent>
      </Tabs>
    </div>
  );
}

function DiscoverTab() {
  const t = useT();
  const sectionTitle = useSectionTitle();
  const discovery = useRequestDiscovery();
  const watchlist = useWatchlistTitleToggle();

  if (discovery.isLoading) return <DiscoverRowsSkeleton />;

  if (discovery.isError) {
    return (
      <div className={cn(PAGE_GUTTER, "flex flex-col items-center gap-4 py-16 text-center")}>
        <p className="text-muted-foreground text-sm">{t("web.requests.hub.discoverFailed")}</p>
        <button
          type="button"
          onClick={() => void discovery.refetch()}
          className="text-primary inline-flex items-center gap-2 text-sm font-medium hover:underline"
        >
          <RefreshCw className="h-4 w-4" />
          {t("common.retry")}
        </button>
      </div>
    );
  }

  // The admin's layout sets the rows and their order; a title row without
  // titles is not in sections and draws nothing.
  const sections = new Map((discovery.data?.sections ?? []).map((s) => [s.key, s]));
  return (
    <div className="space-y-10">
      {(discovery.data?.rows ?? []).map((row) => {
        if (isBrandSourceType(row.type)) {
          return <BrandRow key={row.key} type={row.type} title={sectionTitle(row)} />;
        }
        const section = sections.get(row.key);
        return section ? (
          <DiscoverRow key={row.key} section={section} watchlist={watchlist} />
        ) : null;
      })}
    </div>
  );
}

const BRAND_ROW_SOURCES = {
  studios: { kind: "studio", useCards: useDiscoverStudios },
  networks: { kind: "network", useCards: useDiscoverNetworks },
  genres: { kind: "genre", useCards: useDiscoverGenres },
} as const;

type BrandSourceType = keyof typeof BRAND_ROW_SOURCES;

function isBrandSourceType(type: string): type is BrandSourceType {
  return Object.hasOwn(BRAND_ROW_SOURCES, type);
}

/** A carousel of studios, networks or genres; its list loads only when the layout shows it. */
function BrandRow({ type, title }: { type: BrandSourceType; title: string }) {
  const { kind, useCards } = BRAND_ROW_SOURCES[type];
  const cards = useCards();
  return (
    <BrandCarousel
      kind={kind}
      title={title}
      cards={cards.data}
      isLoading={cards.isLoading}
      isError={cards.isError}
      onRetry={() => void cards.refetch()}
    />
  );
}

function DiscoverRow({
  section,
  watchlist,
}: {
  section: RequestDiscoverySection;
  watchlist: ReturnType<typeof useWatchlistTitleToggle>;
}) {
  const sectionTitle = useSectionTitle();
  if (section.results.length === 0) return null;
  return (
    <MediaCarousel
      title={sectionTitle(section)}
      // A row trimmed to its size has more titles even on a one-page source.
      viewAllHref={
        section.total_pages > 1 || section.total_results > section.results.length
          ? requestDiscoverSectionHref(section.key)
          : undefined
      }
    >
      {section.results.map((item) => (
        <RequestPosterCard
          key={`${item.media_type}-${item.tmdb_id}`}
          variant="discover"
          item={item}
          onToggleWatchlist={watchlist.enabled ? () => watchlist.toggle(item) : undefined}
          isWatchlistPending={watchlist.isPending(item)}
        />
      ))}
    </MediaCarousel>
  );
}

/**
 * The viewer's requests, from whichever system runs them. `onBrowse` opens
 * Discover; it is absent when the profile may not discover or request.
 */
function YoursTab({ onBrowse }: { onBrowse?: () => void }) {
  const t = useT();
  const system = useRequestSystemStatus();
  const plugin = system.data?.active === true;
  const mine = useMyMediaRequests({ limit: 100 }, { enabled: !plugin });
  const empty = (
    <div className="flex flex-col items-center gap-3 py-16 text-center">
      <p className="text-foreground text-sm font-medium">{t("web.requests.hub.empty")}</p>
      {onBrowse ? (
        <>
          <p className="text-muted-foreground max-w-sm text-sm">
            {t("web.requests.hub.emptyHint")}
          </p>
          <Button variant="outline" size="sm" onClick={onBrowse}>
            {t("web.requests.hub.browseDiscover")}
          </Button>
        </>
      ) : null}
    </div>
  );

  if (plugin) {
    return (
      <div className={cn(PAGE_GUTTER, "max-w-5xl")}>
        <PluginRequests
          intro={t(
            onBrowse ? "web.requests.system.yoursIntro" : "web.requests.system.yoursIntroProfile",
          )}
          linkTitles={onBrowse !== undefined}
          empty={empty}
          renderBuiltIn={(requests) => (
            <RequestGroups requests={requests} linkTitles={onBrowse !== undefined} />
          )}
        />
      </div>
    );
  }

  let body: ReactNode;
  // Until the status is read, the list could be the plugin's.
  if (mine.isLoading || system.isLoading) {
    body = <RequestRowsSkeleton />;
  } else if (mine.isError) {
    body = (
      <div className="flex flex-col items-center gap-4 py-16 text-center">
        <p className="text-muted-foreground text-sm">{t("web.requests.hub.loadFailed")}</p>
        <button
          type="button"
          onClick={() => void mine.refetch()}
          className="text-primary inline-flex items-center gap-2 text-sm font-medium hover:underline"
        >
          <RefreshCw className="h-4 w-4" />
          {t("common.retry")}
        </button>
      </div>
    );
  } else if (!mine.data?.length) {
    body = empty;
  } else {
    body = <RequestGroups requests={mine.data} linkTitles={onBrowse !== undefined} />;
  }

  return (
    <div className={cn(PAGE_GUTTER, "max-w-5xl space-y-6")}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-muted-foreground text-sm">
          {onBrowse ? t("web.requests.hub.yoursIntro") : t("web.requests.hub.yoursIntroProfile")}
        </p>
        <StatusHelp />
      </div>
      {body}
    </div>
  );
}

/** Requests of the built-in system, grouped by what happens next, with their actions. */
function RequestGroups({
  requests,
  linkTitles,
}: {
  requests: MediaRequest[];
  linkTitles: boolean;
}) {
  const t = useT();
  const cancelRequest = useCancelMediaRequest();
  const [cancelTarget, setCancelTarget] = useState<MediaRequest | null>(null);
  const cancellingID = cancelRequest.isPending ? cancelRequest.variables : undefined;
  const removeRequest = useRemoveFailedMediaRequest();
  const [removeTarget, setRemoveTarget] = useState<MediaRequest | null>(null);
  const removingID = removeRequest.isPending ? removeRequest.variables : undefined;
  const groups = useMemo(() => groupRequests(requests), [requests]);

  return (
    <>
      <div className="space-y-8">
        {REQUEST_GROUPS.map(({ key, titleKey }) => {
          const items = groups[key];
          if (items.length === 0) return null;
          const headingID = `requests-group-${key}`;
          return (
            <section key={key} aria-labelledby={headingID} className="space-y-1">
              <h2 id={headingID} className="text-foreground text-lg font-semibold">
                {t(titleKey)}
                <span className="text-muted-foreground ms-2 text-sm font-normal tabular-nums">
                  {items.length}
                </span>
              </h2>
              <ul className="divide-border/60 divide-y">
                {items.map((request) => (
                  <RequestRow
                    key={request.id}
                    request={request}
                    linkTitle={linkTitles}
                    // Every request on this tab is the account's own.
                    onCancel={
                      canCancelOwnRequest(request) ? () => setCancelTarget(request) : undefined
                    }
                    isCancelling={cancellingID === request.id}
                    onRemove={
                      canRemoveOwnRequest(request) ? () => setRemoveTarget(request) : undefined
                    }
                    isRemoving={removingID === request.id}
                  />
                ))}
              </ul>
            </section>
          );
        })}
      </div>
      <CancelRequestDialog
        title={cancelTarget?.title ?? ""}
        open={cancelTarget !== null}
        onOpenChange={(open) => {
          if (!open) setCancelTarget(null);
        }}
        onConfirm={() => {
          if (cancelTarget) cancelRequest.mutate(cancelTarget.id);
        }}
        isPending={cancelRequest.isPending}
      />
      <ConfirmDialog
        open={removeTarget !== null}
        onOpenChange={(open) => {
          if (!open) setRemoveTarget(null);
        }}
        title={t("web.requests.remove.title")}
        description={t("web.requests.remove.description", { title: removeTarget?.title ?? "" })}
        confirmLabel={t("web.requests.remove.action")}
        cancelLabel={t("web.requests.cancel.keep")}
        variant="destructive"
        onConfirm={() => {
          if (removeTarget) removeRequest.mutate(removeTarget.id);
        }}
        isPending={removeRequest.isPending}
      />
    </>
  );
}

function RequestRow({
  request,
  linkTitle,
  onCancel,
  isCancelling,
  onRemove,
  isRemoving,
}: {
  request: MediaRequest;
  /** Links the poster and title to the title's page. */
  linkTitle: boolean;
  /** Offered only while the request can still be withdrawn. */
  onCancel?: () => void;
  isCancelling: boolean;
  /** Offered only on a failed request that delivered nothing. */
  onRemove?: () => void;
  isRemoving: boolean;
}) {
  const t = useT();
  const state = requestDisplayState(request.status, request.outcome, request.state);
  const href = requestDetailHref(request.media_type, request.tmdb_id);
  const poster = tmdbImageURL(request.poster_path, "w154");
  const MediaIcon = request.media_type === "series" ? Tv : Film;
  const details = [
    formatMediaType(request.media_type),
    request.year ? numberText(request.year) : "",
    request.seasons?.length ? formatSeasonList(request.seasons) : "",
    state === "partially_available" && request.season_progress?.length
      ? formatSeasonProgress(request.season_progress)
      : "",
  ].filter(Boolean);
  const updated = lastChange(request);
  const posterClass = "bg-muted relative h-[72px] w-12 shrink-0 overflow-hidden rounded-md";
  const posterContent = poster ? (
    <img src={poster} alt="" loading="lazy" className="h-full w-full object-cover" />
  ) : (
    <span className="text-muted-foreground flex h-full items-center justify-center">
      <MediaIcon className="h-4 w-4" />
    </span>
  );

  return (
    <li className="flex gap-3 py-3 sm:gap-4" data-request-id={request.id}>
      {linkTitle ? (
        <ViewTransitionLink to={href} tabIndex={-1} aria-hidden className={posterClass}>
          {posterContent}
        </ViewTransitionLink>
      ) : (
        <div aria-hidden className={posterClass}>
          {posterContent}
        </div>
      )}

      <div className="flex min-w-0 flex-1 flex-col gap-3 sm:flex-row sm:items-center sm:justify-between sm:gap-6">
        <div className="min-w-0 space-y-1">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            {linkTitle ? (
              <ViewTransitionLink
                to={href}
                dir="auto"
                className="bidi-text text-foreground min-w-0 truncate text-sm font-semibold hover:underline"
              >
                {request.title}
              </ViewTransitionLink>
            ) : (
              <span
                dir="auto"
                className="bidi-text text-foreground min-w-0 truncate text-sm font-semibold"
              >
                {request.title}
              </span>
            )}
            {state ? <RequestStatusBadge state={state} /> : null}
          </div>
          <p className="text-muted-foreground text-xs">{details.join(" · ")}</p>
          <RequestAppAttribution name={request.requested_by_app} />
          {request.download ? (
            <RequestDownloadProgress
              download={request.download}
              className="w-64 max-w-full py-0.5"
            />
          ) : null}
          <p className="text-muted-foreground text-xs">
            {t(updated ? "web.requests.hub.requestedUpdated" : "web.requests.hub.requested", {
              created: formatRequestDate(request),
              updated: updated ?? "",
              createdTime: (chunks) => (
                <time
                  dateTime={request.created_at}
                  title={formatDate(request.created_at, "medium")}
                >
                  {chunks}
                </time>
              ),
              updatedTime: (chunks) => (
                <time
                  dateTime={request.updated_at}
                  title={formatDate(request.updated_at, "medium")}
                >
                  {chunks}
                </time>
              ),
            })}
          </p>
          {request.last_error ? (
            <p className="text-destructive text-xs leading-snug break-words">
              {request.last_error}
            </p>
          ) : request.outcome_reason ? (
            <p className="text-muted-foreground text-xs leading-snug break-words">
              {t("web.requests.hub.reason", { reason: request.outcome_reason })}
            </p>
          ) : null}
        </div>

        {onCancel || onRemove || request.library_content_id ? (
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            {request.library_content_id ? (
              <Button asChild variant="outline" size="sm">
                <LibraryItemLink
                  contentId={request.library_content_id}
                  itemType={request.media_type}
                  aria-label={t("web.requests.hub.openInLibraryFor", { title: request.title })}
                >
                  <Library className="h-3.5 w-3.5" aria-hidden />
                  {t("web.requests.hub.openInLibrary")}
                </LibraryItemLink>
              </Button>
            ) : null}
            {onCancel ? (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={onCancel}
                disabled={isCancelling}
                aria-label={t("web.requests.cancel.actionFor", { title: request.title })}
              >
                {t("web.requests.cancel.action")}
              </Button>
            ) : null}
            {onRemove ? (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={onRemove}
                disabled={isRemoving}
                aria-label={t("web.requests.remove.actionFor", { title: request.title })}
              >
                {t("web.requests.remove.action")}
              </Button>
            ) : null}
          </div>
        ) : null}
      </div>
    </li>
  );
}

function StatusHelp() {
  const t = useT();
  return (
    <Popover>
      <PopoverTrigger asChild>
        <Button variant="ghost" size="sm" className="text-muted-foreground -ms-2 sm:ms-0 sm:-me-2">
          <Info className="h-4 w-4" aria-hidden />
          {t("web.requests.hub.statusHelp")}
        </Button>
      </PopoverTrigger>
      <PopoverContent
        align="end"
        collisionPadding={16}
        className="w-80 max-w-[calc(100vw-2rem)] p-4"
      >
        <dl className="space-y-2.5" aria-label={t("web.requests.hub.statuses")}>
          {STATUS_HELP.map(({ state, descriptionKey }) => (
            <div key={state} className="grid grid-cols-[7.5rem_minmax(0,1fr)] items-start gap-3">
              <dt>
                <RequestStatusBadge state={state} className="max-w-full" />
              </dt>
              <dd className="text-muted-foreground text-xs leading-5">{t(descriptionKey)}</dd>
            </div>
          ))}
        </dl>
      </PopoverContent>
    </Popover>
  );
}

function DiscoverRowsSkeleton() {
  const { cardPresentation } = useUICustomization();
  const widthClasses = carouselCardWidthClasses(cardPresentation.poster_size);
  return (
    <div className="space-y-10" aria-hidden>
      {Array.from({ length: 3 }).map((_, row) => (
        <div key={row} className="space-y-5">
          <div className={PAGE_GUTTER}>
            <Skeleton className="h-6 w-48 rounded" />
          </div>
          <div className={cn(PAGE_GUTTER, "flex gap-4 overflow-hidden lg:gap-5")}>
            {Array.from({ length: 10 }).map((_, card) => (
              <div key={card} className={cn(widthClasses, "shrink-0")}>
                <Skeleton className="aspect-[2/3] w-full rounded-xl" />
                <Skeleton className="mt-3 h-4 w-3/4 rounded" />
                <Skeleton className="mt-1.5 h-3 w-1/2 rounded" />
              </div>
            ))}
          </div>
        </div>
      ))}
    </div>
  );
}

function RequestRowsSkeleton() {
  return (
    <div className="space-y-3" aria-hidden>
      {Array.from({ length: 4 }).map((_, index) => (
        <div key={index} className="flex gap-4 py-3">
          <Skeleton className="h-[72px] w-12 rounded-md" />
          <div className="flex-1 space-y-2 pt-1">
            <Skeleton className="h-4 w-48 rounded" />
            <Skeleton className="h-3 w-32 rounded" />
            <Skeleton className="h-3 w-40 rounded" />
          </div>
        </div>
      ))}
    </div>
  );
}

function normalizeRequestTab(value: string | null): RequestTab {
  if (value === "mine") return "yours";
  if (REQUEST_TABS.includes(value as RequestTab)) return value as RequestTab;
  return "discover";
}

function requestGroup(request: MediaRequest): RequestGroupKey {
  switch (requestDisplayState(request.status, request.outcome, request.state)) {
    case "declined":
    case "failed":
      return "attention";
    case "cancelled":
      return "cancelled";
    // A download the library has not scanned yet is still on its way, and a
    // season request lands only when all of its seasons have.
    case "available":
      return "in_library";
    default:
      return "on_the_way";
  }
}

function groupRequests(requests: MediaRequest[]): Record<RequestGroupKey, MediaRequest[]> {
  const groups: Record<RequestGroupKey, MediaRequest[]> = {
    attention: [],
    on_the_way: [],
    in_library: [],
    cancelled: [],
  };
  // The server's order (newest request first) holds within each group, so a
  // row does not jump around when only its state changes.
  for (const request of requests) groups[requestGroup(request)].push(request);
  return groups;
}

/** When the request last changed, if that was after it was made. */
function lastChange(request: MediaRequest): string | null {
  const created = Date.parse(request.created_at);
  const updated = Date.parse(request.updated_at);
  if (!Number.isFinite(created) || !Number.isFinite(updated) || updated - created < 60_000) {
    return null;
  }
  return formatRelativeTime(request.updated_at, {
    absoluteAfterDays: 7,
    absolute: (date) => formatDate(date, "medium"),
  });
}
