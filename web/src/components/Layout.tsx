import {
  lazy,
  startTransition,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useState,
} from "react";
import { Link, useLocation } from "react-router";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { X } from "lucide-react";
import { Avatar, AvatarFallback, AvatarImage } from "@/components/ui/avatar";
import { Sheet, SheetClose, SheetContent, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { useAuth } from "@/hooks/useAuth";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import AppSidebar from "@/components/AppSidebar";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { SiloBrand } from "@/components/SiloBrand";
import { GlobalSearch } from "@/components/GlobalSearch";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { parseCatalogSearchParams } from "@/pages/catalogSearchParams";
import { MobileActions, MobileNavigation } from "@/components/MobileNavigation";
import PageBack from "@/components/PageBack";
import { useRootHeightProperty } from "@/hooks/useRootHeightProperty";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useUserLibraries } from "@/hooks/queries/libraries";
import type { ReactNode, TransitionEvent as ReactTransitionEvent } from "react";
import { useImmediateSidebarCollapse } from "@/hooks/useImmediateSidebarCollapse";
import { prefersReducedMotion } from "@/hooks/usePrefersReducedMotion";
import SidebarItemNavigationProvider from "@/components/SidebarItemNavigationProvider";
import {
  hasRunningSidebarTransition,
  isCollapsedSidebarSurface,
  parseItemNavigationHref,
  SIDEBAR_DETAILS_REVEAL_DEADLINE_MS,
  type SidebarItemNavigationRequest,
} from "@/components/sidebarItemNavigation";
import { useSidebarItemDetailsGate } from "@/hooks/useSidebarItemDetailsGate";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { catalogKeys } from "@/hooks/queries/keys";
import { fetchCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { markCriticalContentLoaded, useCriticalContentLoaded } from "@/lib/startupPriority";
import { useSettingsReturnPath } from "@/hooks/useSettingsReturnPath";
import { lazyWithExtraMessages, useT } from "@/i18n";
import { useSidebarSwap } from "@/hooks/useSidebarSwap";
import { getInitial } from "@/lib/text";

// Only admins see the activity indicator, so everyone else skips downloading it.
const ServerActivity = lazy(() => import("@/components/ServerActivity"));
// Settings swap the app sidebar for their own; it loads with the settings pages.
const UserSettingsSidebar = lazyWithExtraMessages(
  () => import("@/components/settings/UserSettingsSidebar"),
);

// Tailwind's `lg`: the desktop sidebar shows and the phone header hides.
const DESKTOP_MEDIA_QUERY = "(min-width: 64rem)";

/**
 * The lazily loaded activity indicator. Layout wraps every page, so a chunk
 * that fails to load leaves the indicator out instead of breaking the page.
 */
function AdminActivityIndicator() {
  return (
    <LocalErrorBoundary>
      <Suspense fallback={null}>
        <ServerActivity hideWhenEmpty className="max-lg:size-11" />
      </Suspense>
    </LocalErrorBoundary>
  );
}

function MobileLibraryName({ pathname }: { pathname: string }) {
  const { data: libraries } = useUserLibraries();
  const library = libraries?.find((entry) => pathname === `/library/${entry.id}`);
  const t = useT();
  return (
    <span dir="auto" className="truncate text-base font-bold">
      {library?.name ?? t("web.library.page.titleFallback")}
    </span>
  );
}

interface LayoutProps {
  children: ReactNode;
}

export default function Layout({ children }: LayoutProps) {
  const t = useT();
  const mobileHeaderRef = useRootHeightProperty("--detail-header-height");
  const location = useLocation();
  const navigate = useViewTransitionNavigate();
  const queryClient = useQueryClient();
  const [mobileOpen, setMobileOpen] = useState(false);
  const hasDesktopSidebar = useMediaQuery(DESKTOP_MEDIA_QUERY);
  const shortViewport = useMediaQuery("(height < 30rem)");
  // Tracks whether the mobile header should slide off-screen on scroll.
  // We auto-hide on Calendar to maximize vertical room for the sticky week strip
  // and the day timeline below it. Pulling up restores the header.
  const [mobileHeaderHidden, setMobileHeaderHidden] = useState(false);
  const { user } = useAuth();
  const { profile } = useCurrentProfile();
  const criticalContentLoaded = useCriticalContentLoaded();
  // The indicator's four requests wait for Home's first rows (see startupPriority).
  const showAdminActivity = useIsActingAdmin() && criticalContentLoaded;

  const isHomePath = location.pathname === "/";
  // Only Home marks its own first content; every other page releases the
  // deferred widgets as soon as it mounts.
  useEffect(() => {
    if (!isHomePath) markCriticalContentLoaded();
  }, [isHomePath]);
  const isLibraryRoute = location.pathname.startsWith("/library/");
  const isItemRoute = location.pathname.startsWith("/item/");
  const isPersonRoute = location.pathname.startsWith("/person/");
  const isBoxSetRoute = location.pathname.startsWith("/box-sets/");
  const isSettingsRoute = /^\/settings(\/|$)/.test(location.pathname);
  const settingsReturnPath = useSettingsReturnPath(isSettingsRoute, "/");
  const sidebarSwap = useSidebarSwap(isSettingsRoute);
  const itemRouteLocation = `${location.pathname}${location.search}`;
  const catalog =
    location.pathname === "/catalog"
      ? parseCatalogSearchParams(new URLSearchParams(location.search))
      : null;
  const isSearchLandingRoute = catalog?.source === "query" && !catalog.q;
  const isRecommendationsRoute = location.pathname === "/recommendations";
  const isCalendarRoute = location.pathname === "/calendar";
  // The Requests hub, its Discover row pages, and its studio/network/genre
  // browse pages lay out their own gutter so text rows line up with
  // MediaCarousel's edge padding.
  const isRequestsRoute =
    /^\/requests\/?$/.test(location.pathname) ||
    location.pathname.startsWith("/requests/browse/") ||
    location.pathname.startsWith("/requests/discover/");
  // A title outside the library gets the item page's treatment. The old
  // /requests/movie/… and /requests/series/… links redirect there, so they
  // keep it too rather than expanding the sidebar for one frame.
  const isTitleRoute =
    location.pathname.startsWith("/title/") ||
    /^\/requests\/(movie|series)\//.test(location.pathname);
  // A watch-party room owns its own full-height layout; the hub does not.
  const isWatchPartyRoomRoute = /^\/rooms\/(?!join$)[^/]+$/.test(location.pathname);
  // A phone on its side needs the height for content. Move Search and the
  // drawer trigger up beside the profile, keeping just one row of controls.
  const showMobileTabs = !hasDesktopSidebar && !shortViewport;
  const needsNoPadding =
    isHomePath ||
    isWatchPartyRoomRoute ||
    isLibraryRoute ||
    isItemRoute ||
    isBoxSetRoute ||
    isRequestsRoute ||
    isTitleRoute ||
    isSearchLandingRoute ||
    isRecommendationsRoute ||
    isCalendarRoute;

  // Cold item routes commit a lightweight shell while the sidebar collapses.
  // A detail already cached before navigation skips that gate and renders on
  // the destination's first frame.
  const isDetailImmersion = isItemRoute || isPersonRoute || isTitleRoute || isBoxSetRoute;
  const targetDetailImmersion = isDetailImmersion;
  const visualDetailImmersion = useImmediateSidebarCollapse(targetDetailImmersion);
  const {
    itemDetailsReady,
    pendingLocationKey,
    enteredItemFromHome,
    animateHomeItemEntry,
    returnedHomeFromItem,
    prepareItemNavigation,
    reveal: revealItemDetails,
  } = useSidebarItemDetailsGate(location.key, location.pathname, isItemRoute && hasDesktopSidebar, {
    itemRouteLocation,
    itemDetailsAvailableOnEntry: isItemRoute && hasCachedItemDetail(queryClient, itemRouteLocation),
  });

  const revealPreparedItemDetails = useCallback(
    (expectedLocationKey: string) => {
      if (!enteredItemFromHome) {
        revealItemDetails(expectedLocationKey);
        return;
      }

      // A cached detail tree is substantially heavier than the handoff shell.
      // Keep the shell committed while React prepares that tree concurrently,
      // then swap it in atomically instead of blocking the last sidebar frame.
      startTransition(() => revealItemDetails(expectedLocationKey));
    },
    [enteredItemFromHome, revealItemDetails],
  );

  const beginItemNavigation = useCallback(
    (request: SidebarItemNavigationRequest) => {
      const itemTarget = parseItemNavigationHref(request.href, window.location.origin);
      if (isItemRoute || !itemTarget || !hasDesktopSidebar) {
        return false;
      }

      const queryKey = catalogKeys.itemDetail(itemTarget.contentId, itemTarget.libraryId);
      const destination = new URL(request.href, window.location.origin);
      prepareItemNavigation(
        `${destination.pathname}${destination.search}`,
        // This must be read before prefetchQuery. A fast response is still a
        // cold navigation and should keep the lightweight handoff shell.
        queryClient.getQueryData(queryKey) !== undefined,
      );
      void queryClient.prefetchQuery({
        queryKey,
        queryFn: ({ signal }) =>
          fetchCatalogItemDetail(itemTarget.contentId, itemTarget.libraryId, { signal }),
      });
      navigate(request.href, {
        replace: request.replace,
        state: request.state,
      });
      return true;
    },
    [hasDesktopSidebar, isItemRoute, navigate, prepareItemNavigation, queryClient],
  );

  // Transitionend is the fast path. Polling handles reconstructed layers, and
  // the hard deadline guarantees hover expansion or a hidden-tab suspended rAF
  // can never leave the item route on its lightweight shell indefinitely.
  useEffect(() => {
    if (!isItemRoute || !pendingLocationKey) return;

    // A cold prefetch may finish after the route commits. Non-Home entries can
    // reveal at that point; cold Home entries keep the stable handoff shell
    // until the sidebar settles.
    if (!enteredItemFromHome && hasCachedItemDetail(queryClient, itemRouteLocation)) {
      revealPreparedItemDetails(pendingLocationKey);
      return;
    }

    const startedAt = Date.now();
    let timer: number;
    let cancelled = false;

    const revealWhenSettled = () => {
      if (cancelled) return;
      const surface = document.querySelector<HTMLElement>(".sidebar-surface");
      const deadlineReached =
        prefersReducedMotion() || Date.now() - startedAt >= SIDEBAR_DETAILS_REVEAL_DEADLINE_MS;
      if (
        !deadlineReached &&
        surface &&
        (!isCollapsedSidebarSurface(surface) || hasRunningSidebarTransition(surface))
      ) {
        const remaining = SIDEBAR_DETAILS_REVEAL_DEADLINE_MS - (Date.now() - startedAt);
        timer = window.setTimeout(revealWhenSettled, Math.min(50, Math.max(0, remaining)));
        return;
      }
      revealPreparedItemDetails(pendingLocationKey);
    };

    revealWhenSettled();
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [
    enteredItemFromHome,
    isItemRoute,
    itemRouteLocation,
    pendingLocationKey,
    queryClient,
    revealPreparedItemDetails,
  ]);

  const handleSidebarTransitionEnd = useCallback(
    (event: ReactTransitionEvent<HTMLDivElement>) => {
      if (event.propertyName === "transform" && isCollapsedSidebarSurface(event.target)) {
        if (pendingLocationKey) revealPreparedItemDetails(pendingLocationKey);
      }
    },
    [pendingLocationKey, revealPreparedItemDetails],
  );

  // Publish both sidebar states on the document root so out-of-tree chrome
  // (notably ImpersonationBanner, which renders above all routes) can align
  // with the sidebar. The target drives the snapped `--app-sidebar-offset`;
  // the visual state is the same paint handoff `.sidebar-main-stage` uses
  // in-tree, letting that chrome animate its edge instead of jumping.
  //
  // Layout effect, not effect: the sidebar receives `data-collapsed` during
  // render, so publishing these after paint would start the banner's transition
  // a frame late and it would trail the sidebar by ~23px at peak velocity.
  useLayoutEffect(() => {
    const root = document.documentElement;
    // Marks that this shell is mounted, and with it the only element named
    // `main-content`. app.css holds the root view-transition group still while
    // it is set, so the frozen sidebar snapshot cannot cross-fade over the live
    // collapse — and the routes rendered outside this shell keep the default
    // root transition, which is the only thing they have to animate. It also
    // gates `--app-sidebar-offset`: the sidebar only exists while this shell is
    // mounted, so out-of-tree chrome must not reserve room for it elsewhere.
    root.dataset.appShell = "true";
    if (isHomePath) {
      root.dataset.homeRoute = "true";
    } else {
      delete root.dataset.homeRoute;
    }
    if (animateHomeItemEntry) {
      root.dataset.homeItemEntry = "true";
    } else {
      delete root.dataset.homeItemEntry;
    }
    if (returnedHomeFromItem) {
      root.dataset.homeItemReturn = "true";
    } else {
      delete root.dataset.homeItemReturn;
    }
    if (targetDetailImmersion) {
      root.dataset.sidebarCollapsed = "true";
    } else {
      delete root.dataset.sidebarCollapsed;
    }
    if (visualDetailImmersion) {
      root.dataset.sidebarVisualCollapsed = "true";
    } else {
      delete root.dataset.sidebarVisualCollapsed;
    }
    return () => {
      delete root.dataset.appShell;
      delete root.dataset.homeRoute;
      delete root.dataset.homeItemEntry;
      delete root.dataset.homeItemReturn;
      delete root.dataset.sidebarCollapsed;
      delete root.dataset.sidebarVisualCollapsed;
    };
  }, [
    animateHomeItemEntry,
    isHomePath,
    returnedHomeFromItem,
    targetDetailImmersion,
    visualDetailImmersion,
  ]);

  // Auto-hide the mobile header on scroll-down for the Calendar route only.
  // Direction-based (not threshold-based) so a small scroll-up reveals the
  // header even mid-page — matches the iOS Safari pattern.
  useEffect(() => {
    if (!isCalendarRoute) {
      setMobileHeaderHidden(false);
      return;
    }
    let lastY = window.scrollY;
    let ticking = false;
    const onScroll = () => {
      if (ticking) return;
      ticking = true;
      requestAnimationFrame(() => {
        const y = window.scrollY;
        const delta = y - lastY;
        if (Math.abs(delta) > 4) {
          if (delta > 0 && y > 80) setMobileHeaderHidden(true);
          else if (delta < 0) setMobileHeaderHidden(false);
          lastY = y;
        }
        ticking = false;
      });
    };
    window.addEventListener("scroll", onScroll, { passive: true });
    return () => window.removeEventListener("scroll", onScroll);
  }, [isCalendarRoute]);

  // Publish the header visibility on <html> so child sticky elements (e.g. the
  // calendar's WeekNavigator wrapper) can pin closer to the viewport top when
  // the mobile header is off-screen — keeping the visual gap from collapsing.
  useEffect(() => {
    const root = document.documentElement;
    if (mobileHeaderHidden) {
      root.dataset.mobileHeaderHidden = "true";
    } else {
      delete root.dataset.mobileHeaderHidden;
    }
    return () => {
      delete root.dataset.mobileHeaderHidden;
    };
  }, [mobileHeaderHidden]);

  // The phone menu has no place on a desktop-width window: its Open menu
  // button is hidden there, and the sidebar it duplicates is showing.
  useEffect(() => {
    const desktopMedia = window.matchMedia(DESKTOP_MEDIA_QUERY);
    const closeMobileNavigation = (event: MediaQueryListEvent) => {
      if (event.matches) setMobileOpen(false);
    };
    desktopMedia.addEventListener("change", closeMobileNavigation);
    return () => desktopMedia.removeEventListener("change", closeMobileNavigation);
  }, []);

  return (
    <SidebarItemNavigationProvider
      begin={beginItemNavigation}
      itemDetailsReady={itemDetailsReady}
      enteredItemFromHome={enteredItemFromHome}
    >
      <div className="bg-background relative flow-root min-h-dvh overflow-x-clip max-lg:ps-(--safe-start) max-lg:pe-(--safe-end)">
        <a
          href="#main-content"
          className="focus:bg-background focus:text-foreground focus:ring-ring sr-only focus:not-sr-only focus:fixed focus:start-4 focus:top-4 focus:z-50 focus:rounded-lg focus:px-4 focus:py-2 focus:text-sm focus:font-medium focus:ring-2 focus:outline-none"
        >
          {t("web.shell.layout.skipToContent")}
        </a>
        <GlobalSearch />
        <div className="from-primary/8 pointer-events-none fixed inset-x-0 top-0 z-0 h-40 bg-gradient-to-b to-transparent blur-3xl" />
        {/* Desktop sidebar — hidden below lg. Its box stays 260px wide in both
          states; `collapsed` only drives the moving frame that hides everything
          past the 64px rail, so entering a detail page never resizes it. */}
        <div className="hidden lg:block" onTransitionEnd={handleSidebarTransitionEnd}>
          {isSettingsRoute ? (
            // Settings take over the sidebar column rather than adding a
            // second one beside it. The placeholder holds the column's place
            // while the chunk loads; if it fails to load, the app sidebar
            // stands in so the page stays usable.
            <LocalErrorBoundary
              fallback={<AppSidebar collapsed={visualDetailImmersion} swap={sidebarSwap} />}
            >
              <Suspense
                fallback={
                  <div className="border-sidebar-border/70 bg-sidebar/92 fixed start-0 top-0 bottom-0 z-40 w-[260px] border-e" />
                }
              >
                <UserSettingsSidebar backTo={settingsReturnPath} swap={sidebarSwap} />
              </Suspense>
            </LocalErrorBoundary>
          ) : (
            <AppSidebar collapsed={visualDetailImmersion} swap={sidebarSwap} />
          )}
        </div>

        <Sheet open={mobileOpen} onOpenChange={setMobileOpen}>
          <div
            ref={mobileHeaderRef}
            data-sticky-header
            className={`mobile-header bg-background/95 border-border/50 sticky top-(--impersonation-banner-height) z-30 flex items-center justify-between gap-1 border-b px-3 pt-[env(safe-area-inset-top)] backdrop-blur-xl transition-transform duration-200 ease-out motion-reduce:transition-none lg:hidden ${mobileHeaderHidden ? "-translate-y-[140%]" : ""}`}
          >
            <div className="flex h-14 min-w-0 items-center gap-1">
              {(isLibraryRoute || catalog) && <PageBack inline />}
              {isLibraryRoute && !hasDesktopSidebar ? (
                <MobileLibraryName pathname={location.pathname} />
              ) : (
                <ViewTransitionLink to="/" className="flex h-11 min-w-0 items-center">
                  <SiloBrand className="-ms-3 h-10 w-[104px] max-w-full" />
                </ViewTransitionLink>
              )}
            </div>
            <div className="flex shrink-0 items-center gap-1">
              {!showMobileTabs && <MobileActions compact searching={catalog?.source === "query"} />}
              {showAdminActivity && <AdminActivityIndicator />}
              <Link
                to="/settings"
                aria-label={t("web.shell.layout.profileSettings", {
                  name: profile?.name ?? user?.username ?? t("web.shell.profile.fallbackName"),
                })}
                className="flex size-11 items-center justify-center rounded-full transition-transform active:scale-[0.98]"
              >
                <Avatar className="size-8">
                  {profile?.avatar_url ? (
                    <AvatarImage src={profile.avatar_url} alt={profile.name} />
                  ) : null}
                  <AvatarFallback className="bg-primary text-primary-foreground text-xs font-bold">
                    {getInitial(profile?.name ?? user?.username ?? "?")}
                  </AvatarFallback>
                </Avatar>
              </Link>
            </div>
          </div>
          {showMobileTabs && <MobileNavigation home={isHomePath} source={catalog?.source} />}

          {/* The drawer's close button sits above the sidebar in its logo row. */}
          <SheetContent
            side="left"
            showCloseButton={false}
            onCloseAutoFocus={(event) => {
              // Radix runs this after the drawer has gone, so focus that was
              // inside it is back on the body. Anything else was focused by
              // the page just chosen (the catalog's search field), so keep it
              // there rather than pulling it back to Open menu.
              // At desktop width Open menu is hidden, so focus goes to the
              // main content instead, as in the admin area.
              const active = document.activeElement;
              if (active && active !== document.body && active !== document.documentElement) {
                event.preventDefault();
              } else if (window.matchMedia(DESKTOP_MEDIA_QUERY).matches) {
                event.preventDefault();
                document.getElementById("main-content")?.focus({ preventScroll: true });
              }
            }}
            className="mobile-drawer w-[260px] max-w-full border-e-0 p-0 sm:max-w-[260px]"
          >
            <SheetHeader className="sr-only">
              <SheetTitle>{t("web.shell.layout.navigationTitle")}</SheetTitle>
            </SheetHeader>
            <SheetClose asChild>
              <button
                type="button"
                aria-label={t("web.ui.close")}
                className="text-muted-foreground hover:text-foreground hover:bg-accent focus-visible:ring-ring/60 absolute end-3 top-[calc(2.25rem+env(safe-area-inset-top))] z-50 flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-xl transition-colors focus-visible:ring-[3px] focus-visible:outline-none"
              >
                <X className="h-5 w-5" aria-hidden="true" />
              </button>
            </SheetClose>
            <AppSidebar onNavigate={() => setMobileOpen(false)} />
          </SheetContent>
        </Sheet>

        {/* Desktop admin activity indicator (top-right below any impersonation
            banner, hidden on mobile) */}
        {showAdminActivity && (
          <div className="fixed end-5 top-[calc(1.5rem+var(--impersonation-banner-height))] z-40 hidden lg:block">
            <AdminActivityIndicator />
          </div>
        )}

        {/* Main content — offset by sidebar width on desktop. `scroll-mt-24`
          keeps Skip to content's jump clear of the pinned phone header. */}
        <main
          id="main-content"
          tabIndex={-1}
          data-sidebar-target-collapsed={targetDetailImmersion ? "true" : undefined}
          data-sidebar-visual-collapsed={visualDetailImmersion ? "true" : undefined}
          className={`sidebar-main-stage relative min-h-[calc(100dvh-var(--detail-header-height,0px))] scroll-mt-24 pb-(--playback-bar-clearance) outline-none lg:scroll-mt-0 ${
            targetDetailImmersion ? "lg:ms-16" : "lg:ms-[260px]"
          }`}
          style={{ viewTransitionName: "main-content" }}
        >
          {needsNoPadding ? (
            children
          ) : (
            // `--page-gutter` is published so fixed page chrome (the collection
            // editor's save bar) can line up with this content column.
            <div className="relative z-10 px-(--page-gutter) py-4 [--page-gutter:1rem] sm:[--page-gutter:1.5rem] lg:py-8 lg:[--page-gutter:2.5rem] xl:[--page-gutter:3rem]">
              {children}
            </div>
          )}
        </main>
      </div>
    </SidebarItemNavigationProvider>
  );
}

/**
 * Reports whether the detail for the item route currently being entered is
 * already in the query cache — either prefetched by `beginItemNavigation` or
 * left behind by an earlier visit.
 */
function hasCachedItemDetail(queryClient: QueryClient, itemRouteLocation: string): boolean {
  const target = parseItemNavigationHref(itemRouteLocation, window.location.origin);
  if (!target) return false;
  return (
    queryClient.getQueryData(catalogKeys.itemDetail(target.contentId, target.libraryId)) !==
    undefined
  );
}
