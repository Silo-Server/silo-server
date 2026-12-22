import { useState, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef } from "react";
import type { ReactNode } from "react";
import { Link, useLocation, useParams } from "react-router";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import {
  getProfileMenuSide,
  getSidebarContentSide,
  groupAppNavLinks,
  isSidebarExpanded,
  isSidebarRailCollapsed,
  sidebarSurfaceStyle,
  UNCATEGORIZED_APP_GROUP,
  type AppNavLink,
} from "@/components/AppSidebar.logic";
import AdminActivityIndicator from "@/components/AdminActivityIndicator";
import { SiloBrand } from "@/components/SiloBrand";
import { findLibraryType } from "@/components/admin/libraries/libraryTypes";
import { useAuth } from "@/hooks/useAuth";
import { useIntentPrefetch } from "@/hooks/useIntentPrefetch";
import { speculationAllowed } from "@/lib/intentPrefetch";
import {
  ensureExtraMessages,
  loadAdminTranslations,
  requestAdminMessages,
  requestExtraMessages,
  useT,
} from "@/i18n";
import { getAppLocale } from "@/lib/appLocale";
import { useSidebarEntrance, type SidebarSwap } from "@/hooks/useSidebarSwap";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { navigateToPluginRoute } from "@/lib/buildPluginHref";
import { useUserLibraries } from "@/hooks/queries/libraries";
import { useProfiles } from "@/hooks/queries/profiles";
import { canSwitchProfile } from "@/lib/profile-management";
import { useUnreadNotificationCount } from "@/hooks/queries/notifications";
import { useNotificationCapability } from "@/hooks/queries/notificationWebhooks";
import { usePluginSettingsList } from "@/hooks/queries/pluginSettings";
import { useCriticalContentLoaded } from "@/lib/startupPriority";
import { useMyMediaRequests, useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useRequestSystemStatus } from "@/hooks/queries/useRequestSystem";
import { WaitingRequestsText } from "@/components/requests/WaitingRequestsText";
import { canReportIssues } from "@/api/v2/issues";
import { useIssueStatus } from "@/hooks/queries/issues";
import { useSidebarPins, useToggleSidebarPin } from "@/hooks/queries/sidebarPins";
import { menuItemPinRef, usePinLabel } from "@/hooks/queries/pinLabels";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { SEARCH_SHORTCUT_LABEL } from "@/lib/keyboardShortcut";
import { pluginRouteHref } from "@/lib/pluginRouteHref";
import { cn } from "@/lib/utils";
import {
  buildLibraryCollectionCatalogHref,
  buildPersonalCatalogHref,
  buildQueryCatalogHref,
  buildSectionCatalogHref,
  buildUserCollectionCatalogHref,
  parseCatalogSearchParams,
  sameCatalogDestination,
} from "@/pages/catalogSearchParams";
import { Avatar, AvatarFallback, AvatarImage } from "@/components/ui/avatar";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  Library,
  Search,
  Heart,
  List,
  Clock,
  Flag,
  FolderOpen,
  LogOut,
  UserCircle,
  Shield,
  Settings,
  Sparkles,
  CalendarDays,
  Home,
  UsersRound,
  ChevronDown,
  ChevronRight,
  PinOff,
  LayoutGrid,
  Puzzle,
  Send,
  Bell,
} from "lucide-react";
import { useUICustomization } from "@/hooks/useUICustomization";
import { menuItemKey } from "@/lib/uiCustomization";
import { Direction } from "radix-ui";
import { getInitial } from "@/lib/text";

// Same icons the admin library-type picker shows; Library only for a type the
// picker does not know.
function getLibraryIcon(type: string) {
  const Icon = findLibraryType(type)?.icon ?? Library;
  return <Icon className="h-[18px] w-[18px]" />;
}

function getLibraryIdFromPathname(pathname: string): number | null {
  const match = pathname.match(/^\/library\/(\d+)(?:\/|$)/);
  if (!match) return null;
  const id = Number(match[1]);
  return Number.isInteger(id) && id > 0 ? id : null;
}

/**
 * Nav row label. The surface never changes width, so labels keep their full
 * layout box in both states and only fade — the moving frame hides them. Animating
 * `max-width` here used to reflow the whole nav subtree on every frame.
 */
function SidebarLabel({
  children,
  show,
  dir,
}: {
  children: ReactNode;
  show: boolean;
  /** "auto" for a name someone typed, so a cut one keeps its start in either script. */
  dir?: "auto";
}) {
  return (
    <span
      dir={dir}
      className={`sidebar-fade max-w-[180px] truncate ${show ? "opacity-100" : "opacity-0"}`}
    >
      {children}
    </span>
  );
}

/** Marks an icon whose item has a count, while the collapsed sidebar hides the count. */
function SidebarCountDot({ show }: { show: boolean }) {
  return (
    <span
      aria-hidden="true"
      className={`sidebar-fade absolute -end-0.5 -top-0.5 h-2 w-2 rounded-full ${
        show ? "opacity-100" : "opacity-0"
      }`}
      style={{ background: "var(--primary)" }}
    />
  );
}

function SidebarCount({ children, show }: { children: ReactNode; show: boolean }) {
  return (
    <span
      className={`sidebar-fade ms-auto rounded-full px-1.5 py-0.5 text-[0.625rem] leading-none font-semibold ${
        show ? "opacity-100" : "opacity-0"
      }`}
      style={{ background: "var(--primary)", color: "var(--primary-foreground)" }}
    >
      {children}
    </span>
  );
}

function SidebarSectionHeader({
  children,
  show,
  collapsible = false,
  expanded = false,
  onToggle,
}: {
  children: ReactNode;
  show: boolean;
  collapsible?: boolean;
  expanded?: boolean;
  onToggle?: () => void;
}) {
  const t = useT();
  const textClass =
    "text-muted-foreground text-[0.625rem] font-semibold tracking-[0.22em] uppercase";

  // Centred on the 64px rail, not on the 260px surface. `-left-3` cancels the
  // nav's own `px-3`, so this box starts at the sidebar's left edge and spans
  // exactly the rail — otherwise the dash sits 12px right of centre.
  const collapsedDivider = (
    <div
      className={`sidebar-fade absolute inset-y-0 -start-3 flex w-16 items-center justify-center ${
        show ? "pointer-events-none opacity-0" : "opacity-100"
      }`}
      aria-hidden="true"
    >
      <div className="bg-sidebar-section-divider h-px w-5 rounded-full" />
    </div>
  );

  if (collapsible) {
    return (
      <div className="relative mb-2">
        {collapsedDivider}
        <button
          type="button"
          onClick={onToggle}
          disabled={!show}
          aria-hidden={!show}
          aria-expanded={expanded}
          aria-label={t(expanded ? "web.shell.sidebar.collapse" : "web.shell.sidebar.expand", {
            name: String(children),
          })}
          tabIndex={show ? 0 : -1}
          className={`${textClass} sidebar-fade hover:text-sidebar-foreground flex h-5 w-full items-center gap-1 px-3 ${
            show ? "opacity-100" : "pointer-events-none opacity-0"
          }`}
        >
          {expanded ? <ChevronDown className="h-3 w-3" /> : <ChevronRight className="h-3 w-3" />}
          <span>{children}</span>
        </button>
      </div>
    );
  }

  return (
    <div className="relative mb-2 px-3">
      {collapsedDivider}
      <div
        aria-hidden={!show}
        className={`${textClass} sidebar-fade flex h-5 items-center ${
          show ? "opacity-100" : "opacity-0"
        }`}
      >
        {children}
      </div>
    </div>
  );
}

interface AppSidebarProps {
  onNavigate?: () => void;
  collapsed?: boolean;
  /**
   * Put the admin's server activity button on the Admin row. Only the desktop
   * sidebar sets it; the phone header has its own.
   */
  showActivity?: boolean;
  /** Set when this sidebar just replaced the settings sidebar; see useSidebarSwap. */
  swap?: SidebarSwap | null;
}

/**
 * The menu's Settings item opens the settings shell on its first page. Loading
 * their code when the menu opens means the click lands on a drawn page rather
 * than a blank frame while the chunks arrive. Opening the menu is not choosing
 * Settings, so Save-Data and 2G skip it (`speculationAllowed`).
 */
function preloadSettings() {
  requestExtraMessages();
  void import("@/pages/SettingsLayout");
  void import("@/components/settings/UserSettingsSidebar");
  void import("@/pages/settings/PlaybackSettings");
}

/**
 * The admin area's code and text, warmed when the Admin link shows intent. The
 * returned promise settles once the code and both catalogs have, so the
 * prefetch slot stays taken until then.
 */
function preloadAdmin(): Promise<unknown> {
  requestAdminMessages();
  requestExtraMessages();
  return Promise.allSettled([
    import("@/components/AdminLayout"),
    loadAdminTranslations(getAppLocale().catalog),
    ensureExtraMessages(),
  ]);
}

interface ResolvedPrimaryMenuLink {
  key: string;
  href: string;
  label: string;
  icon: ReactNode;
  /** "auto" when the label is a library, section or collection name. */
  dir?: "auto";
}

export default function AppSidebar({
  onNavigate,
  collapsed = false,
  swap,
  showActivity = false,
}: AppSidebarProps) {
  const t = useT();
  const pinLabelIdBase = useId();
  const dir = Direction.useDirection();
  const entrance = useSidebarEntrance(swap);
  const location = useLocation();
  const navigate = useViewTransitionNavigate();
  const params = useParams<{ libraryId: string }>();
  const { user, logout, clearProfile } = useAuth();
  const { profile } = useCurrentProfile();
  // The sidebar stays mounted, so it refetches a stale household on focus:
  // otherwise a limit raised elsewhere would keep Switch Profile hidden
  // until a reload.
  const household = useProfiles({ enabled: profile != null, refetchOnWindowFocus: true });
  // Switch Profile leads to the picker, which is pointless with one profile
  // and no room for another. A PIN-protected profile keeps it: going back to
  // the picker locks the profile without signing out. Until the household
  // loads (or when it fails to) the item stays, as it always did.
  const showSwitchProfile =
    profile != null &&
    (profile.has_pin ||
      !household.isSuccess ||
      canSwitchProfile(household.data.length, household.maxProfiles));
  const displayName = profile?.name ?? user?.username ?? t("web.shell.profile.fallbackName");
  const showAdminNav = useIsActingAdmin();
  const adminIntent = useIntentPrefetch(showAdminNav ? "/admin" : null, preloadAdmin, "intent");
  const { data: libraries } = useUserLibraries();
  const { pins } = useSidebarPins();
  const { togglePin, canToggle } = useToggleSidebarPin();
  const { primaryMenu } = useUICustomization();
  const { data: pluginSettings } = usePluginSettingsList();
  const requestStatus = useRequestFeatureStatus();
  const requestsEnabled = requestStatus.data?.requests_enabled === true;
  // A profile blocked from requests keeps the hub only to see and cancel the
  // requests it made itself, so the link shows only when it has some. For
  // such a profile the server lists only its own requests.
  const profileRequestsBlocked = profile?.requests_allowed === false;
  const ownRequests = useMyMediaRequests(
    { limit: 1 },
    { enabled: requestsEnabled && profileRequestsBlocked, pollDownloads: false },
  );
  // A blocked profile can still be the one who approves requests.
  const requestSystem = useRequestSystemStatus({ enabled: requestsEnabled, poll: true });
  const showRequestsNav =
    requestsEnabled &&
    (!profileRequestsBlocked ||
      (ownRequests.data?.length ?? 0) > 0 ||
      (requestSystem.data?.approves.length ?? 0) > 0);
  const waitingRequests = requestSystem.data?.waiting ?? 0;
  const showIssuesNav = canReportIssues(useIssueStatus().data);
  // Optimistic while loading (the setting defaults to on, so hiding until the
  // capability resolves would flash); hidden when the admin kill switch is off
  // or the server has no notifications API (worker modes → query errors).
  const notificationCapability = useNotificationCapability();
  const showNotificationsNav = notificationCapability.isError
    ? false
    : (notificationCapability.data?.in_app.enabled ?? true);
  // The badge waits for the page's first content (see startupPriority).
  const criticalContentLoaded = useCriticalContentLoaded();
  const { data: unreadNotifications } = useUnreadNotificationCount(
    Boolean(profile) && showNotificationsNav && criticalContentLoaded,
  );
  const pluginNavLinks = useMemo(() => {
    const installations = pluginSettings?.installations ?? [];
    const links: AppNavLink[] = [];
    for (const inst of installations) {
      for (const route of inst.routes) {
        if (!route.navigable || route.navigation_kind !== "user") continue;
        links.push({
          id: `${inst.id}:${route.id || route.path}`,
          basePath: pluginRouteHref(inst.id, route.path),
          label: route.navigation_label || inst.plugin_id,
          pluginId: inst.plugin_id,
          category: inst.category,
        });
      }
    }
    return links;
  }, [pluginSettings]);
  // Grouped view of the Apps entries (null → keep the flat list under the
  // single "Apps" header). See groupAppNavLinks for the SDK category contract.
  const pluginNavGroups = useMemo(() => groupAppNavLinks(pluginNavLinks), [pluginNavLinks]);
  // Pins and menu shortcuts store the title from when they were pinned; show
  // the row's or collection's current title instead.
  const pinRefs = useMemo(
    () => [
      ...(primaryMenu?.items ?? []).flatMap((item) => menuItemPinRef(item) ?? []),
      ...Object.entries(pins).flatMap(([libraryId, libraryPins]) =>
        libraryPins.map((pin) => ({ ...pin, libraryId: Number(libraryId) })),
      ),
    ],
    [pins, primaryMenu],
  );
  const pinLabel = usePinLabel(pinRefs);
  const primaryMenuLinks = useMemo<ResolvedPrimaryMenuLink[] | null>(() => {
    if (!primaryMenu) return null;

    return primaryMenu.items.flatMap((item): ResolvedPrimaryMenuLink[] => {
      const key = menuItemKey(item);
      if (item.type === "library") {
        const library = libraries?.find((candidate) => candidate.id === item.library_id);
        if (!library) return [];
        return [
          {
            key,
            href: `/library/${library.id}`,
            label: item.label || library.name,
            icon: getLibraryIcon(library.type),
            dir: "auto",
          },
        ];
      }
      if (item.type === "section") {
        if (!libraries?.some((candidate) => candidate.id === item.library_id)) return [];
        const label = pinLabel(menuItemPinRef(item));
        return [
          {
            key,
            href: buildSectionCatalogHref({
              scope: "library",
              libraryId: item.library_id,
              sectionId: item.section_id,
              title: label,
            }),
            label,
            icon: <LayoutGrid className="h-[18px] w-[18px] shrink-0" />,
            dir: "auto",
          },
        ];
      }
      if (item.type === "collection") {
        if (
          item.library_id !== undefined &&
          !libraries?.some((candidate) => candidate.id === item.library_id)
        ) {
          return [];
        }
        const label = pinLabel(menuItemPinRef(item));
        return [
          {
            key,
            href:
              item.library_id === undefined
                ? buildUserCollectionCatalogHref(item.collection_id, label)
                : buildLibraryCollectionCatalogHref(item.collection_id, label, item.library_id),
            label,
            icon: <FolderOpen className="h-[18px] w-[18px] shrink-0" />,
            dir: "auto",
          },
        ];
      }

      switch (item.destination) {
        case "home":
          return [
            {
              key,
              href: "/",
              label: t("web.shell.sidebar.home"),
              icon: <Home className="h-[18px] w-[18px] shrink-0" />,
            },
          ];
        case "for_you":
          return [
            {
              key,
              href: "/recommendations",
              label: t("web.shell.sidebar.forYou"),
              icon: <Sparkles className="h-[18px] w-[18px] shrink-0" />,
            },
          ];
        case "calendar":
          return [
            {
              key,
              href: "/calendar",
              label: t("web.shell.sidebar.calendar"),
              icon: <CalendarDays className="h-[18px] w-[18px] shrink-0" />,
            },
          ];
        // These contract built-ins identify global media destinations, not a
        // particular library. Web does not currently have complete global
        // routes for all four media families (notably music), so omit them
        // instead of silently changing their meaning to the first matching
        // library. An explicit `library` menu item remains fully supported.
        case "movies":
        case "series":
        case "music":
        case "audiobooks":
          return [];
      }
    });
  }, [libraries, pinLabel, primaryMenu, t]);
  const showDiscoverNav = primaryMenuLinks === null || showRequestsNav || showNotificationsNav;

  const catalogState = useMemo(
    () =>
      location.pathname === "/catalog"
        ? parseCatalogSearchParams(new URLSearchParams(location.search))
        : null,
    [location.pathname, location.search],
  );
  const activeLibraryId =
    params.libraryId && Number.isInteger(Number(params.libraryId))
      ? Number(params.libraryId)
      : (getLibraryIdFromPathname(location.pathname) ??
        (catalogState?.source === "section" && catalogState.scope === "library"
          ? (catalogState.library_id ?? null)
          : catalogState?.source === "library_collection"
            ? (catalogState.library_id ?? null)
            : null));
  // Hover-to-expand when collapsed (150ms enter delay prevents accidental expansion)
  const [hovered, setHovered] = useState(false);
  const [profileMenuOpen, setProfileMenuOpen] = useState(false);
  const [activityOpen, setActivityOpen] = useState(false);
  const hoverTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const handleMouseEnter = useCallback(() => {
    if (!collapsed) return;
    hoverTimerRef.current = setTimeout(() => setHovered(true), 150);
  }, [collapsed]);
  const cancelHoverExpand = useCallback(() => {
    if (hoverTimerRef.current) clearTimeout(hoverTimerRef.current);
    hoverTimerRef.current = null;
  }, []);
  const handleMouseLeave = useCallback(() => {
    cancelHoverExpand();
    if (profileMenuOpen || activityOpen) return;
    setHovered(false);
  }, [cancelHoverExpand, profileMenuOpen, activityOpen]);
  // `activityOpen` alone holds the sidebar expanded. Closing also drops the
  // hover, since leaving the sidebar for the panel was ignored above.
  const handleActivityOpenChange = useCallback(
    (open: boolean) => {
      cancelHoverExpand();
      setActivityOpen(open);
      if (!open) setHovered(false);
    },
    [cancelHoverExpand],
  );
  useEffect(() => {
    return () => {
      if (hoverTimerRef.current) clearTimeout(hoverTimerRef.current);
    };
  }, []);

  const sidebarExpanded = isSidebarExpanded(collapsed, hovered, profileMenuOpen || activityOpen);
  const showLabels = sidebarExpanded;
  const railCollapsed = isSidebarRailCollapsed(collapsed, sidebarExpanded);
  // While the rail is hover-expanded over a title's page, leaving that page
  // keeps the sidebar at full width: nothing slides. Chrome that follows the
  // sidebar's collapse (app.css, `.follows-sidebar-collapse`) reads this to
  // skip its hold, or it would start at the rail's edge and slide over the
  // already-wide sidebar. A layout effect, so the attribute is still set on
  // the frame the offset snaps.
  const overlayExpanded = collapsed && sidebarExpanded;
  useLayoutEffect(() => {
    if (!overlayExpanded) return;
    const root = document.documentElement;
    root.dataset.sidebarOverlayExpanded = "true";
    return () => {
      delete root.dataset.sidebarOverlayExpanded;
    };
  }, [overlayExpanded]);
  const [librariesExpanded, setLibrariesExpanded] = useState(true);
  const [expandedLibraries, setExpandedLibraries] = useState<Set<number>>(
    () =>
      new Set(
        Object.keys(pins)
          .map(Number)
          .filter((id) => Number.isInteger(id) && id > 0),
      ),
  );

  const toggleLibraryExpand = useCallback((libId: number) => {
    setExpandedLibraries((prev) => {
      const next = new Set(prev);
      if (next.has(libId)) {
        next.delete(libId);
      } else {
        next.add(libId);
      }
      return next;
    });
  }, []);

  function isActive(href: string, exact?: boolean) {
    if (exact) return location.pathname === href;
    return location.pathname === href || location.pathname.startsWith(`${href}/`);
  }

  function isCatalogSourceActive(source: "query" | "favorites" | "watchlist" | "history") {
    return location.pathname === "/catalog" && catalogState?.source === source;
  }

  function isPinnedCatalogActive(
    libId: number,
    pin: { type: "collection" | "section"; id: string },
  ) {
    if (location.pathname !== "/catalog" || !catalogState) {
      return false;
    }

    if (pin.type === "collection") {
      return (
        catalogState.source === "library_collection" &&
        catalogState.collection_id === pin.id &&
        catalogState.library_id === libId
      );
    }

    return (
      catalogState.source === "section" &&
      catalogState.scope === "library" &&
      catalogState.library_id === libId &&
      catalogState.section_id === pin.id
    );
  }

  const navLinkClass = (href: string, exact?: boolean) =>
    navLinkClassForState(isActive(href, exact));

  const navLinkClassForState = (active: boolean) =>
    `relative flex items-center gap-2.5 rounded-xl px-3 py-3 text-[0.8125rem] font-medium transition-all duration-200 ${
      active
        ? "text-sidebar-accent-foreground bg-sidebar-accent/90 shadow-[0_16px_30px_-24px_rgba(0,0,0,0.7)]"
        : "text-muted-foreground hover:text-sidebar-foreground hover:bg-sidebar-accent/70"
    }`;

  const renderAppNavList = (links: AppNavLink[]) => (
    <ul className="list-none space-y-0.5">
      {links.map((link) => (
        <li key={link.id}>
          <a
            href={link.basePath}
            onClick={(e) => {
              e.preventDefault();
              void navigateToPluginRoute(link.basePath);
              onNavigate?.();
            }}
            className={navLinkClassForState(false)}
            title={link.pluginId}
          >
            <Puzzle className="h-[18px] w-[18px] shrink-0" />
            <SidebarLabel show={showLabels}>{link.label}</SidebarLabel>
          </a>
        </li>
      ))}
    </ul>
  );

  return (
    // The surface is 260px wide in every state; `data-collapsed` only drives the
    // moving overflow frame that narrows it to the 64px rail. The right border lives on a
    // border box, so the border rides along and lands exactly on the rail edge.
    <aside
      // Arrowing into the sidebar lands on the current page's entry.
      data-nav-group
      data-collapsed={railCollapsed ? "true" : undefined}
      className="border-sidebar-border/70 sidebar-surface fixed start-0 top-0 bottom-0 z-40 w-[260px] overflow-hidden border-e"
      onMouseEnter={handleMouseEnter}
      onMouseLeave={handleMouseLeave}
      style={sidebarSurfaceStyle({ collapsed, sidebarExpanded })}
    >
      {/* Counter-translated by exactly what the frame above moves, so every
          pixel of the sidebar stays put on screen while the frame's edge wipes
          across it. The blur lives here rather than on the frame precisely
          because this layer never moves relative to the viewport — its 40px
          backdrop is sampled from a region that never changes. */}
      <div
        data-sidebar-entrance={entrance}
        className="bg-sidebar/88 sidebar-inner flex h-full w-[260px] flex-col backdrop-blur-2xl"
      >
        {/* Logo — the wordmark and the mark cross-fade in place. Swapping the
          variant outright would pop at the very start of the collapse. */}
        <ViewTransitionLink
          to="/"
          onClick={onNavigate}
          aria-label={t("web.shell.sidebar.goHome")}
          className="sidebar-logo focus-visible:ring-ring/50 relative flex h-24 items-center transition-opacity hover:opacity-85 focus-visible:ring-[3px] focus-visible:outline-none"
        >
          <span
            aria-hidden={!showLabels}
            className={`sidebar-fade absolute start-5 ${showLabels ? "opacity-100" : "opacity-0"}`}
          >
            <SiloBrand variant="wordmark" className="h-12 w-[112px]" />
          </span>
          <span
            aria-hidden={showLabels}
            className={`sidebar-fade absolute start-3.5 ${showLabels ? "opacity-0" : "opacity-100"}`}
          >
            <SiloBrand variant="mark" className="h-9 w-9" />
          </span>
        </ViewTransitionLink>

        {/* Main nav */}
        <nav
          aria-label={t("web.shell.sidebar.mainNavigation")}
          className="sidebar-nav sidebar-scroll flex-1 space-y-7 overflow-y-auto px-3 pb-5"
        >
          {/* Home and Search open the sidebar. A customized primary menu replaces
              Home with an ordered shortcut rail, Search stays fixed after it,
              and the full library tree remains available below as a safe
              browsing fallback. */}
          <ul className="mb-4 list-none space-y-0.5">
            {primaryMenuLinks ? (
              primaryMenuLinks.map((link) => {
                const [targetPath, targetQuery] = link.href.split("?", 2);
                const active =
                  targetPath === "/"
                    ? isActive("/", true)
                    : targetPath === "/catalog" && targetQuery !== undefined && catalogState
                      ? sameCatalogDestination(
                          catalogState,
                          parseCatalogSearchParams(new URLSearchParams(targetQuery)),
                        )
                      : targetQuery === undefined
                        ? location.pathname === targetPath ||
                          location.pathname.startsWith(`${targetPath}/`)
                        : location.pathname === targetPath && location.search === `?${targetQuery}`;
                return (
                  <li key={link.key}>
                    <ViewTransitionLink
                      to={link.href}
                      onClick={onNavigate}
                      className={navLinkClassForState(active)}
                      aria-current={active ? "page" : undefined}
                    >
                      {active ? (
                        <span
                          className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                          style={{ background: "var(--primary)" }}
                        />
                      ) : null}
                      {link.icon}
                      <SidebarLabel show={showLabels} dir={link.dir}>
                        {link.label}
                      </SidebarLabel>
                    </ViewTransitionLink>
                  </li>
                );
              })
            ) : (
              <li>
                <ViewTransitionLink
                  to="/"
                  onClick={onNavigate}
                  className={navLinkClass("/", true)}
                  aria-current={isActive("/", true) ? "page" : undefined}
                >
                  {isActive("/", true) && (
                    <span
                      className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                      style={{ background: "var(--primary)" }}
                    />
                  )}
                  <Home className="h-[18px] w-[18px] shrink-0" />
                  <SidebarLabel show={showLabels}>{t("web.shell.sidebar.home")}</SidebarLabel>
                </ViewTransitionLink>
              </li>
            )}
            <li>
              <ViewTransitionLink
                to={buildQueryCatalogHref()}
                onClick={onNavigate}
                className={navLinkClassForState(isCatalogSourceActive("query"))}
                aria-current={isCatalogSourceActive("query") ? "page" : undefined}
              >
                {isCatalogSourceActive("query") && (
                  <span
                    className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                    style={{ background: "var(--primary)" }}
                  />
                )}
                <Search className="h-[18px] w-[18px] shrink-0" />
                <SidebarLabel show={showLabels}>{t("web.shell.sidebar.search")}</SidebarLabel>
                <kbd
                  aria-hidden={!showLabels}
                  className={`bg-muted text-muted-foreground sidebar-fade pointer-events-none ms-auto hidden rounded border px-1.5 py-0.5 text-[0.625rem] font-medium select-none lg:inline-flex ${
                    showLabels ? "opacity-100" : "opacity-0"
                  }`}
                >
                  {SEARCH_SHORTCUT_LABEL}
                </kbd>
              </ViewTransitionLink>
            </li>
          </ul>

          {/* Libraries */}
          {libraries && libraries.length > 0 && (
            <div className="sidebar-libraries">
              <SidebarSectionHeader
                show={showLabels}
                collapsible
                expanded={librariesExpanded}
                onToggle={() => setLibrariesExpanded((v) => !v)}
              >
                {t("web.shell.sidebar.libraries")}
              </SidebarSectionHeader>
              {(showLabels ? librariesExpanded : true) && (
                <ul className="list-none space-y-0.5">
                  {libraries.map((lib) => {
                    const baseHref = `/library/${lib.id}`;
                    const active = activeLibraryId === lib.id;
                    const href =
                      active && location.pathname === baseHref
                        ? `${baseHref}${location.search}`
                        : baseHref;
                    const libraryPins = pins[String(lib.id)] ?? [];
                    const hasPins = libraryPins.length > 0;
                    const isExpanded = hasPins && !expandedLibraries.has(lib.id);

                    return (
                      <li key={lib.id}>
                        {/* Library row: icon + name link + chevron (if pins) */}
                        <div
                          className={`relative flex items-center rounded-lg text-[0.8125rem] font-medium transition-colors duration-150 ${
                            active
                              ? "text-sidebar-accent-foreground bg-sidebar-accent"
                              : "text-muted-foreground hover:text-sidebar-foreground hover:bg-sidebar-accent"
                          }`}
                        >
                          {active && (
                            <span
                              className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                              style={{ background: "var(--primary)" }}
                            />
                          )}
                          {/* The chevron sits after the name so every library
                            icon stays in the same column as the other nav
                            icons, with or without pins and on the rail. */}
                          <ViewTransitionLink
                            to={href}
                            onClick={onNavigate}
                            className="flex min-w-0 flex-1 items-center gap-2.5 py-2.5 ps-3"
                            aria-current={active ? "page" : undefined}
                          >
                            <span className="flex w-[18px] flex-shrink-0 items-center justify-center">
                              {getLibraryIcon(lib.type)}
                            </span>
                            <SidebarLabel show={showLabels} dir="auto">
                              {lib.name}
                            </SidebarLabel>
                          </ViewTransitionLink>
                          {hasPins ? (
                            <button
                              type="button"
                              onClick={() => toggleLibraryExpand(lib.id)}
                              disabled={!showLabels}
                              aria-hidden={!showLabels}
                              tabIndex={showLabels ? 0 : -1}
                              className={`sidebar-fade flex items-center self-stretch px-3 ${
                                showLabels ? "opacity-100" : "pointer-events-none opacity-0"
                              }`}
                              aria-label={t(
                                isExpanded
                                  ? "web.shell.sidebar.collapse"
                                  : "web.shell.sidebar.expand",
                                { name: lib.name },
                              )}
                              aria-expanded={isExpanded}
                            >
                              {isExpanded ? (
                                <ChevronDown className="h-3.5 w-3.5 opacity-60" />
                              ) : (
                                <ChevronRight className="h-3.5 w-3.5 opacity-60" />
                              )}
                            </button>
                          ) : (
                            <span className="w-3 shrink-0" />
                          )}
                        </div>

                        {/* Pinned items under this library — hidden when collapsed */}
                        {showLabels && hasPins && isExpanded && (
                          <div className="border-sidebar-border ms-3 space-y-0.5 border-s ps-2">
                            {libraryPins.map((pin) => {
                              const label = pinLabel({ ...pin, libraryId: lib.id });
                              const pinHref =
                                pin.type === "collection"
                                  ? buildLibraryCollectionCatalogHref(pin.id, label, lib.id)
                                  : buildSectionCatalogHref({
                                      scope: "library",
                                      libraryId: lib.id,
                                      sectionId: pin.id,
                                      title: label,
                                    });
                              const pinActive = isPinnedCatalogActive(lib.id, pin);
                              const pinLabelId = `${pinLabelIdBase}-${lib.id}-${pin.type}-${pin.id}`;

                              return (
                                <div
                                  key={`${pin.type}-${pin.id}`}
                                  className="group/row relative flex items-center"
                                >
                                  {/* The end padding keeps the label clear of the unpin
                                    button whenever it shows: always on touch, and on
                                    hover or focus under a fine pointer, where the label
                                    keeps its full width at rest. */}
                                  <ViewTransitionLink
                                    to={pinHref}
                                    onClick={onNavigate}
                                    className={`flex min-w-0 flex-1 items-center gap-2 rounded-xl px-2.5 py-2.5 text-[0.78125rem] font-medium transition-colors duration-150 ${
                                      canToggle
                                        ? "pe-7 group-focus-within/row:pe-7 group-hover/row:pe-7 [:where(:root[data-fine-pointer=true])_&]:pe-2.5"
                                        : ""
                                    } ${
                                      pinActive
                                        ? "text-sidebar-accent-foreground bg-sidebar-accent/90"
                                        : "text-muted-foreground hover:text-sidebar-foreground hover:bg-sidebar-accent/70"
                                    }`}
                                  >
                                    {pin.type === "collection" ? (
                                      <FolderOpen className="h-3.5 w-3.5 shrink-0 opacity-60" />
                                    ) : (
                                      <LayoutGrid className="h-3.5 w-3.5 shrink-0 opacity-60" />
                                    )}
                                    <span id={pinLabelId} dir="auto" className="bidi-text truncate">
                                      {label}
                                    </span>
                                  </ViewTransitionLink>
                                  {canToggle ? (
                                    <button
                                      type="button"
                                      onClick={() =>
                                        togglePin(lib.id, {
                                          type: pin.type,
                                          id: pin.id,
                                          label: pin.label,
                                        })
                                      }
                                      className="pointer-reveal text-muted-foreground hover:text-destructive absolute end-1 rounded p-1.5 transition-none"
                                      title={t("web.shell.sidebar.unpin")}
                                      aria-label={t("web.shell.sidebar.unpin")}
                                      aria-describedby={pinLabelId}
                                    >
                                      <PinOff className="h-3 w-3" />
                                    </button>
                                  ) : null}
                                </div>
                              );
                            })}
                          </div>
                        )}
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>
          )}

          {/* Discover. A customized primary menu drops For You and Calendar, so
              the section can be left with nothing to show. */}
          {showDiscoverNav && (
            <div>
              <SidebarSectionHeader show={showLabels}>
                {t("web.shell.sidebar.discover")}
              </SidebarSectionHeader>
              <ul className="list-none space-y-0.5">
                {primaryMenuLinks === null ? (
                  <li>
                    <ViewTransitionLink
                      to="/recommendations"
                      onClick={onNavigate}
                      className={navLinkClass("/recommendations")}
                      aria-current={isActive("/recommendations") ? "page" : undefined}
                    >
                      {isActive("/recommendations") && (
                        <span
                          className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                          style={{ background: "var(--primary)" }}
                        />
                      )}
                      <Sparkles className="h-[18px] w-[18px] shrink-0" />
                      <SidebarLabel show={showLabels}>{t("web.shell.sidebar.forYou")}</SidebarLabel>
                    </ViewTransitionLink>
                  </li>
                ) : null}
                {showRequestsNav && (
                  <li>
                    <ViewTransitionLink
                      to="/requests"
                      onClick={onNavigate}
                      className={navLinkClass("/requests")}
                      aria-current={isActive("/requests") ? "page" : undefined}
                    >
                      {isActive("/requests") && (
                        <span
                          className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                          style={{ background: "var(--primary)" }}
                        />
                      )}
                      <span className="relative shrink-0">
                        <Send className="h-[18px] w-[18px] shrink-0" />
                        {waitingRequests > 0 && <SidebarCountDot show={!showLabels} />}
                      </span>
                      <SidebarLabel show={showLabels}>
                        {t("web.shell.sidebar.requests")}
                      </SidebarLabel>
                      {waitingRequests > 0 && (
                        <SidebarCount show={showLabels}>
                          <WaitingRequestsText count={waitingRequests} />
                        </SidebarCount>
                      )}
                    </ViewTransitionLink>
                  </li>
                )}
                {primaryMenuLinks === null ? (
                  <li>
                    <ViewTransitionLink
                      to="/calendar"
                      onClick={onNavigate}
                      className={navLinkClass("/calendar")}
                      aria-current={isActive("/calendar") ? "page" : undefined}
                    >
                      {isActive("/calendar") && (
                        <span
                          className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                          style={{ background: "var(--primary)" }}
                        />
                      )}
                      <CalendarDays className="h-[18px] w-[18px] shrink-0" />
                      <SidebarLabel show={showLabels}>
                        {t("web.shell.sidebar.calendar")}
                      </SidebarLabel>
                    </ViewTransitionLink>
                  </li>
                ) : null}
                {showNotificationsNav && (
                  <li>
                    <ViewTransitionLink
                      to="/notifications"
                      onClick={onNavigate}
                      className={navLinkClass("/notifications")}
                      aria-current={isActive("/notifications") ? "page" : undefined}
                    >
                      {isActive("/notifications") && (
                        <span
                          className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                          style={{ background: "var(--primary)" }}
                        />
                      )}
                      <span className="relative shrink-0">
                        <Bell className="h-[18px] w-[18px] shrink-0" />
                        {(unreadNotifications ?? 0) > 0 && <SidebarCountDot show={!showLabels} />}
                      </span>
                      <SidebarLabel show={showLabels}>
                        {t("web.shell.sidebar.notifications")}
                      </SidebarLabel>
                      {(unreadNotifications ?? 0) > 0 && (
                        <SidebarCount show={showLabels}>
                          {(unreadNotifications ?? 0) > 99
                            ? t("web.shell.sidebar.unreadOverflow")
                            : unreadNotifications}
                        </SidebarCount>
                      )}
                    </ViewTransitionLink>
                  </li>
                )}
              </ul>
            </div>
          )}

          {/* Your Stuff */}
          <div className="sidebar-personal">
            <SidebarSectionHeader show={showLabels}>
              {t("web.shell.sidebar.yourStuff")}
            </SidebarSectionHeader>
            <ul className="list-none space-y-0.5">
              <li>
                <ViewTransitionLink
                  to={buildPersonalCatalogHref("favorites")}
                  onClick={onNavigate}
                  className={navLinkClassForState(isCatalogSourceActive("favorites"))}
                  aria-current={isCatalogSourceActive("favorites") ? "page" : undefined}
                >
                  {isCatalogSourceActive("favorites") && (
                    <span
                      className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                      style={{ background: "var(--primary)" }}
                    />
                  )}
                  <Heart className="h-[18px] w-[18px] shrink-0" />
                  <SidebarLabel show={showLabels}>{t("web.shell.sidebar.favorites")}</SidebarLabel>
                </ViewTransitionLink>
              </li>
              <li>
                <ViewTransitionLink
                  to={buildPersonalCatalogHref("watchlist")}
                  onClick={onNavigate}
                  className={navLinkClassForState(isCatalogSourceActive("watchlist"))}
                  aria-current={isCatalogSourceActive("watchlist") ? "page" : undefined}
                >
                  {isCatalogSourceActive("watchlist") && (
                    <span
                      className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                      style={{ background: "var(--primary)" }}
                    />
                  )}
                  <List className="h-[18px] w-[18px] shrink-0" />
                  <SidebarLabel show={showLabels}>{t("web.shell.sidebar.watchlist")}</SidebarLabel>
                </ViewTransitionLink>
              </li>
              <li>
                <ViewTransitionLink
                  to="/rooms"
                  onClick={onNavigate}
                  className={navLinkClass("/rooms")}
                  aria-current={isActive("/rooms") ? "page" : undefined}
                >
                  {isActive("/rooms") && (
                    <span
                      className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                      style={{ background: "var(--primary)" }}
                    />
                  )}
                  <UsersRound className="h-[18px] w-[18px] shrink-0" />
                  <SidebarLabel show={showLabels}>{t("web.shell.sidebar.watchParty")}</SidebarLabel>
                </ViewTransitionLink>
              </li>
              <li>
                <ViewTransitionLink
                  to="/collections"
                  onClick={onNavigate}
                  className={navLinkClass("/collections")}
                  aria-current={isActive("/collections") ? "page" : undefined}
                >
                  {isActive("/collections") && (
                    <span
                      className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                      style={{ background: "var(--primary)" }}
                    />
                  )}
                  <FolderOpen className="h-[18px] w-[18px] shrink-0" />
                  <SidebarLabel show={showLabels}>
                    {t("web.shell.sidebar.collections")}
                  </SidebarLabel>
                </ViewTransitionLink>
              </li>
              <li>
                <ViewTransitionLink
                  to={buildPersonalCatalogHref("history")}
                  onClick={onNavigate}
                  className={navLinkClassForState(isCatalogSourceActive("history"))}
                  aria-current={isCatalogSourceActive("history") ? "page" : undefined}
                >
                  {isCatalogSourceActive("history") && (
                    <span
                      className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                      style={{ background: "var(--primary)" }}
                    />
                  )}
                  <Clock className="h-[18px] w-[18px] shrink-0" />
                  <SidebarLabel show={showLabels}>{t("web.shell.sidebar.history")}</SidebarLabel>
                </ViewTransitionLink>
              </li>
              {showIssuesNav && (
                <li>
                  <ViewTransitionLink
                    to="/issues"
                    onClick={onNavigate}
                    className={navLinkClass("/issues")}
                    aria-current={isActive("/issues") ? "page" : undefined}
                  >
                    {isActive("/issues") && (
                      <span
                        className="absolute start-0 top-1/2 h-[18px] w-[3px] -translate-y-1/2 rounded-e-sm"
                        style={{ background: "var(--primary)" }}
                      />
                    )}
                    <Flag className="h-[18px] w-[18px] shrink-0" />
                    <SidebarLabel show={showLabels}>{t("web.issues.sidebar.label")}</SidebarLabel>
                  </ViewTransitionLink>
                </li>
              )}
            </ul>
          </div>

          {/* Apps (plugin-supplied user navigation), grouped by the first
            segment of the manifest's slash-delimited category when 2+
            distinct categories exist; flat list otherwise. */}
          {pluginNavLinks.length > 0 && (
            <div className="sidebar-apps">
              <SidebarSectionHeader show={showLabels}>
                {t("web.shell.sidebar.apps")}
              </SidebarSectionHeader>
              {pluginNavGroups ? (
                <div className="space-y-3">
                  {pluginNavGroups.map((group) => (
                    <div key={group.category} className="sidebar-apps-group">
                      <SidebarSectionHeader show={showLabels}>
                        {group.category === UNCATEGORIZED_APP_GROUP
                          ? t("web.shell.sidebar.otherApps")
                          : group.category}
                      </SidebarSectionHeader>
                      {renderAppNavList(group.links)}
                    </div>
                  ))}
                </div>
              ) : (
                renderAppNavList(pluginNavLinks)
              )}
            </div>
          )}
        </nav>

        {/* Footer */}
        <div className="sidebar-footer border-sidebar-border/70 space-y-2 border-t px-3 py-3">
          {showAdminNav && (
            <div className="relative">
              <Link
                to="/admin"
                onClick={onNavigate}
                {...adminIntent}
                // Keeps a long translated label clear of the activity button.
                className={cn(navLinkClass("/admin"), showActivity && "pe-12")}
                aria-current={isActive("/admin") ? "page" : undefined}
              >
                <Shield className="h-[18px] w-[18px] shrink-0" />
                <SidebarLabel show={showLabels}>{t("web.shell.sidebar.admin")}</SidebarLabel>
              </Link>
              {/* A sibling of the link, not inside it: a button can't nest in
                  an anchor. Expanded, the button ends the row, 18px inside the
                  sidebar's edge, so the panel's offset puts it 8px past that
                  edge. On the rail only the count shows, on the shield's
                  corner; opening it expands the sidebar. Expanding moves the
                  button, so pointing at the count doesn't expand the rail: the
                  click would land on the Admin link left under the pointer.
                  The count grows inward from a fixed outer edge, so "99+"
                  isn't cut off by the rail. */}
              {showActivity && (
                <div
                  onMouseEnter={railCollapsed ? cancelHoverExpand : undefined}
                  onMouseLeave={railCollapsed ? handleMouseEnter : undefined}
                  className={
                    railCollapsed
                      ? "absolute start-[43px] top-px -translate-x-full rtl:translate-x-full"
                      : "absolute end-1.5 top-1/2 -translate-y-1/2"
                  }
                >
                  <AdminActivityIndicator
                    compact={railCollapsed}
                    side={getSidebarContentSide(dir)}
                    align="end"
                    sideOffset={26}
                    onOpenChange={handleActivityOpenChange}
                  />
                </div>
              )}
            </div>
          )}

          {/* User profile dropdown */}
          <DropdownMenu
            onOpenChange={(open) => {
              if (hoverTimerRef.current) clearTimeout(hoverTimerRef.current);
              hoverTimerRef.current = null;
              setProfileMenuOpen(open);
              if (open && speculationAllowed()) preloadSettings();
              if (!open && !collapsed) return;
              setHovered(open);
            }}
          >
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                aria-label={t("web.shell.sidebar.profileMenu", { name: displayName })}
                // Left-anchored in both states: `mx-auto` would centre the avatar
                // in the 260px surface, i.e. far outside the 64px rail, and any
                // width swap here would pop at the start of the collapse.
                className="hover:bg-sidebar-accent/70 flex w-full items-center gap-2.5 rounded-xl px-3 py-3 transition-colors duration-150"
              >
                {/* Same 18px slot every nav icon sits in. The avatar is 28px, so
                    left-aligning it like an icon would push its centre 5px right
                    of the rail's icon column; centring it on the slot lines it up
                    with the shield above in the rail, and lines the name below up
                    with the nav labels when expanded. */}
                <span className="flex w-[18px] shrink-0 items-center justify-center">
                  <Avatar className="h-7 w-7 shrink-0">
                    {profile?.avatar_url ? (
                      <AvatarImage src={profile.avatar_url} alt={profile.name} />
                    ) : null}
                    <AvatarFallback className="bg-primary text-primary-foreground text-xs font-bold shadow-[0_14px_32px_-20px_rgba(0,0,0,0.8)]">
                      {getInitial(profile?.name ?? user?.username ?? "?")}
                    </AvatarFallback>
                  </Avatar>
                </span>
                <span
                  dir="auto"
                  className={`text-sidebar-foreground sidebar-fade max-w-[180px] truncate text-[0.8125rem] font-medium ${
                    showLabels ? "opacity-100" : "opacity-0"
                  }`}
                >
                  {displayName}
                </span>
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent
              side={getProfileMenuSide(collapsed, dir)}
              align="start"
              className="w-[min(20rem,calc(100vw-1.5rem))] rounded-2xl p-2"
            >
              <DropdownMenuLabel className="flex items-center gap-3 px-2 py-2">
                <Avatar className="h-10 w-10">
                  {profile?.avatar_url ? (
                    <AvatarImage src={profile.avatar_url} alt={profile.name} />
                  ) : null}
                  <AvatarFallback className="bg-primary text-primary-foreground text-sm font-bold">
                    {getInitial(profile?.name ?? user?.username ?? "?")}
                  </AvatarFallback>
                </Avatar>
                {/* w-fit keeps a short name on the start side; the column would
                    stretch it, and dir="auto" would then push it to the far edge. */}
                <div className="flex min-w-0 flex-col">
                  <span
                    dir="auto"
                    className="w-fit max-w-full truncate text-[0.875rem] font-semibold"
                  >
                    {displayName}
                  </span>
                  {profile && user?.username && user.username !== profile.name && (
                    <span
                      dir="auto"
                      className="text-muted-foreground w-fit max-w-full truncate text-[0.6875rem] font-normal"
                    >
                      {user.username}
                    </span>
                  )}
                </div>
              </DropdownMenuLabel>

              <DropdownMenuSeparator />

              <DropdownMenuItem
                onClick={() => {
                  navigate("/settings");
                  onNavigate?.();
                }}
                className="gap-2.5 rounded-lg px-2.5 py-2 text-[0.8125rem]"
              >
                <Settings className="h-[18px] w-[18px]" />
                {t("web.shell.sidebar.settings")}
              </DropdownMenuItem>

              <DropdownMenuSeparator />

              <div className="flex flex-col gap-1 pt-0.5">
                {showSwitchProfile && (
                  <DropdownMenuItem
                    onClick={() => {
                      clearProfile();
                      navigate("/profiles");
                      onNavigate?.();
                    }}
                    className="border-sidebar-border/60 bg-sidebar-accent/40 hover:bg-sidebar-accent focus:bg-sidebar-accent gap-3 rounded-xl border px-3 py-3 text-[0.8125rem] font-semibold"
                  >
                    <UserCircle className="h-[18px] w-[18px]" />
                    {t("web.shell.sidebar.switchProfile")}
                  </DropdownMenuItem>
                )}
                <DropdownMenuItem
                  onClick={logout}
                  className="border-sidebar-border/60 bg-sidebar-accent/40 hover:bg-sidebar-accent focus:bg-sidebar-accent gap-3 rounded-xl border px-3 py-3 text-[0.8125rem] font-semibold"
                >
                  <LogOut className="h-[18px] w-[18px]" />
                  {t("web.shell.sidebar.logout")}
                </DropdownMenuItem>
              </div>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>
    </aside>
  );
}
