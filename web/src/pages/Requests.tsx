import { Navigate, useSearchParams } from "react-router";
import { RefreshCw } from "lucide-react";
import BrandCarousel from "@/components/BrandCarousel";
import MediaCarousel from "@/components/MediaCarousel";
import RequestPosterCard from "@/components/RequestPosterCard";
import { RecordsLoading, RequestRecordList } from "@/components/requests/RequestRecordList";
import { RequestSystemOffline } from "@/components/requests/RequestSystemOffline";
import { RequestSystemQueue } from "@/components/requests/RequestSystemQueue";
import { WaitingRequestsText } from "@/components/requests/WaitingRequestsText";
import { FullBleedPageHeader } from "@/components/page/PageHeader";
import SearchBar from "@/components/SearchBar";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import type { RequestDiscoverySection } from "@/api/types";
import {
  useDiscoverGenres,
  useDiscoverNetworks,
  useDiscoverStudios,
  useRequestDiscovery,
} from "@/hooks/queries/useRequests";
import { useRequestSystemStatus } from "@/hooks/queries/useRequestSystem";
import { useProfileRequestsAllowed } from "@/hooks/useCanRequest";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useWatchlistTitleToggle } from "@/hooks/useWatchlistTitleToggle";
import { useUICustomization } from "@/hooks/useUICustomization";
import { requestDiscoverSectionHref, requestSearchHref } from "@/lib/mediaRequests";
import { useSectionTitle } from "@/lib/sectionTitle";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";
import { cn } from "@/lib/utils";
import { useT } from "@/i18n";

type RequestTab = "discover" | "yours" | "queue";
const REQUEST_TABS = ["discover", "yours", "queue"] as const;
const PAGE_GUTTER = "px-4 sm:px-6 lg:px-10 xl:px-12";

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
      <FullBleedPageHeader
        title={t("web.requests.title")}
        subtitle={t("web.requests.hub.blockedIntro")}
      />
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
      <FullBleedPageHeader
        title={t("web.requests.title")}
        subtitle={t(mayRequest ? "web.requests.hub.intro" : "web.requests.hub.blockedIntro")}
        actions={
          // Search is the app's own search page, which lists titles to request.
          mayRequest ? (
            <div className="w-[calc(100vw-2rem)] max-w-full sm:w-72">
              <SearchBar
                placeholder={t("web.requests.hub.search")}
                buildSearchHref={(query) => requestSearchHref(query)}
              />
            </div>
          ) : undefined
        }
      />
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
            {showQueue ? <RequestSystemQueue linkTitles={mayRequest} /> : <RecordsLoading />}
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
          item={item}
          onToggleWatchlist={watchlist.enabled ? () => watchlist.toggle(item) : undefined}
          isWatchlistPending={watchlist.isPending(item)}
        />
      ))}
    </MediaCarousel>
  );
}

/** Blocked profiles can see their own records, but cannot browse titles. */
function YoursTab({ onBrowse }: { onBrowse?: () => void }) {
  const t = useT();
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

  return (
    <div className={cn(PAGE_GUTTER, "max-w-5xl space-y-6")}>
      <p className="text-muted-foreground text-sm">
        {t(onBrowse ? "web.requests.system.yoursIntro" : "web.requests.system.yoursIntroProfile")}
      </p>
      <RequestRecordList
        view="mine"
        linkTitles={onBrowse !== undefined}
        loadFailed={t("web.requests.hub.loadFailed")}
        empty={empty}
      />
    </div>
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

function normalizeRequestTab(value: string | null): RequestTab {
  if (value === "mine") return "yours";
  if (REQUEST_TABS.includes(value as RequestTab)) return value as RequestTab;
  return "discover";
}
