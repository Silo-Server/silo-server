import {
  lazy,
  Suspense,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";
import {
  createBrowserRouter,
  createRoutesFromElements,
  Outlet,
  Routes,
  Route,
  Navigate,
  useLocation,
  useNavigate,
  useParams,
  useSearchParams,
} from "react-router";
// The DOM build of the provider is the same component with `ReactDOM.flushSync`
// wired in, which is what lets a view-transition navigation apply its state
// inside `startViewTransition`. Links across the app opt into view transitions.
import { RouterProvider } from "react-router/dom";
import { QueryClientProvider, useQueryClient } from "@tanstack/react-query";
import { queryClient } from "@/lib/query-client";
import { AuthProvider, useAuth } from "@/hooks/useAuth";
import { captureProfileRequestContext } from "@/api/client";
import { notificationScope } from "@/api/v2/notifications";
import { notificationKeys } from "@/hooks/queries/keys";
import { syncWebPushSubscription } from "@/lib/webPush";
import { CHANGE_PASSWORD_PATH } from "@/hooks/usePostSignInNavigation";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { canUsePageTransitions } from "@/hooks/useViewTransition";
import { useNavigationDirection } from "@/hooks/useNavigationDirection";
import { useScrollRestoration } from "@/hooks/useScrollRestoration";
import { ThemeProvider } from "@/hooks/useTheme";
import { DateTimeFormatProvider, useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { LocaleProvider } from "@/hooks/useAppLocale";
import { ensureExtraMessages, lazyWithExtraMessages, useT } from "@/i18n";
import { BrandingProvider } from "@/contexts/BrandingProvider";
import { UICustomizationProvider } from "@/contexts/UICustomizationProvider";
import { ErrorBoundary } from "@/components/ErrorBoundary";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { RouteLoading } from "@/components/RouteLoading";
import ImpersonationBanner from "@/components/ImpersonationBanner";
import { loadStoredImpersonationAdminSession } from "@/lib/impersonationSession";
import { Toaster } from "@/components/ui/sonner";
import { RealtimeEventsProvider } from "@/components/RealtimeEventsProvider";
import { useEventChannel } from "@/components/realtimeEventsContext";
import { useTVRealtime } from "@/hooks/queries/tv";
import { useSettingValuesRealtime } from "@/hooks/queries/settingValues";
import Layout from "@/components/Layout";
import { MetadataActionProvider } from "@/components/MediaItemMenu";
import { useRemoteBackKey } from "@/hooks/useRemoteBackKey";
import { pageOpened } from "@/lib/spatialNavigation";
import Home from "@/pages/Home";
import { useIssueStatus } from "@/hooks/queries/issues";
import { canReportIssues } from "@/api/v2/issues";
import { Button } from "@/components/ui/button";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import { useRequestsAccess } from "@/hooks/useCanRequest";
import { OnboardingGate } from "@/components/onboarding/OnboardingGate";
import {
  WatchPlaybackBar,
  WatchPlaybackHost,
  WatchPlaybackProvider,
} from "@/playback/WatchPlaybackChrome";
import { AudiobookPlaybackProvider } from "@/pages/audiobooks/player/audiobookPlaybackContext";
import {
  buildLegacyBrowseCatalogHref,
  buildPersonalCatalogHref,
  buildQueryCatalogHref,
  buildUserCollectionCatalogHref,
} from "@/pages/catalogSearchParams";
import LegacyAdminActivityRedirect from "@/pages/LegacyAdminActivityRedirect";
import LegacyAdminHomeRowsRedirect from "@/pages/LegacyAdminHomeRowsRedirect";
import LegacyRequestDetailRedirect from "@/pages/LegacyRequestDetailRedirect";
import { buildLegacyWebhookSyncRedirectTarget } from "@/lib/webhookSync";
import {
  belongsToSomeoneElse,
  leavePageTarget,
  markEntry,
  personId,
  setPageAside,
  showPage,
} from "@/lib/pageOwner";
import { toast } from "sonner";
import { prefetchRoutes, scheduleWhenIdle, type RouteChunkImport } from "@/lib/routeChunkPrefetch";
import { LIVE_PATH, LIVE_WATCH_PATH } from "@/lib/tv/paths";
import { loadImageCapabilities } from "@/lib/artworkWidths";
import { useCriticalContentLoaded } from "@/lib/startupPriority";
import { importCatalog } from "@/pages/catalogRoute";
import { ITEM_CONTENT_IMPORTS, importItemDetail } from "@/pages/itemDetailRoute";

// Hot routes keep their import factory in a named binding so the idle warm-up
// below can pull the chunks before the user navigates. See HOT_ROUTE_CHUNKS.
const importLibraryPage = () => import("@/pages/LibraryPage");
const importPersonDetail = () => import("@/pages/PersonDetail");
const importCollections = () => import("@/pages/Collections");
const importRecommendations = () => import("@/pages/Recommendations");
const importWatchRoute = () => import("@/pages/WatchRoute");

const AdminLayout = lazyWithExtraMessages(() => import("@/components/AdminLayout"));
const AdminDownloadPreparationsRefresh = lazy(
  () => import("@/components/AdminDownloadPreparationsRefresh"),
);
const SettingsLayout = lazyWithExtraMessages(() => import("@/pages/SettingsLayout"));
const SignedInSessions = lazyWithExtraMessages(() => import("@/pages/settings/SignedInSessions"));
const Login = lazy(() => import("@/pages/Login"));
const OAuthComplete = lazy(() => import("@/pages/OAuthComplete"));
const ActivateDevice = lazy(() => import("@/pages/ActivateDevice"));
const SetupWizard = lazyWithExtraMessages(() => import("@/pages/SetupWizard"));
const Profiles = lazyWithExtraMessages(() => import("@/pages/Profiles"));
const Catalog = lazyWithExtraMessages(importCatalog);
const LibraryPage = lazyWithExtraMessages(importLibraryPage);
const ItemDetail = lazyWithExtraMessages(importItemDetail);
const EbookReader = lazyWithExtraMessages(() => import("@/pages/EbookReader"));
const PersonDetail = lazyWithExtraMessages(importPersonDetail);
const BoxSetPage = lazyWithExtraMessages(() => import("@/pages/BoxSetPage"));
const Collections = lazyWithExtraMessages(importCollections);
const CollectionEditorPage = lazyWithExtraMessages(() => import("@/pages/CollectionEditorPage"));
const Notifications = lazyWithExtraMessages(() => import("@/pages/Notifications"));
const DeviceSettings = lazyWithExtraMessages(() => import("@/pages/settings/DeviceSettings"));
const PlaybackSettings = lazyWithExtraMessages(() => import("@/pages/settings/PlaybackSettings"));
const NotificationsSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/NotificationsSettings"),
);
const YourDataSettings = lazyWithExtraMessages(() => import("@/pages/settings/YourDataSettings"));
const Requests = lazyWithExtraMessages(() => import("@/pages/Requests"));
const RequestBrowse = lazyWithExtraMessages(() => import("@/pages/RequestBrowse"));
const RequestDiscoverSection = lazyWithExtraMessages(
  () => import("@/pages/RequestDiscoverSection"),
);
const TitleDetail = lazyWithExtraMessages(() => import("@/pages/TitleDetail"));
const AdminDashboard = lazyWithExtraMessages(() => import("@/pages/AdminDashboard"));
const AdminLogs = lazyWithExtraMessages(() => import("@/pages/AdminLogs"));
const AdminDiagnostics = lazyWithExtraMessages(() => import("@/pages/AdminDiagnostics"));
const AdminAccessGroups = lazyWithExtraMessages(() => import("@/pages/AdminAccessGroups"));
const AdminUsers = lazyWithExtraMessages(() => import("@/pages/AdminUsers"));
const AdminRequests = lazyWithExtraMessages(() => import("@/pages/AdminRequests"));
const AdminIssues = lazyWithExtraMessages(() => import("@/pages/AdminIssues"));
const Issues = lazyWithExtraMessages(() => import("@/pages/Issues"));
const IssueDetail = lazyWithExtraMessages(() => import("@/pages/IssueDetail"));
const AdminDevices = lazyWithExtraMessages(() => import("@/pages/AdminDevices"));
const AdminLibraries = lazyWithExtraMessages(() => import("@/pages/AdminLibraries"));
const AdminAutoscan = lazyWithExtraMessages(() => import("@/pages/AdminAutoscan"));
const AdminAutoscanActivity = lazyWithExtraMessages(() => import("@/pages/AdminAutoscanActivity"));
const AdminSettingsLayout = lazyWithExtraMessages(
  () => import("@/pages/admin-settings/AdminSettingsLayout"),
);
const AdminNodes = lazyWithExtraMessages(() => import("@/pages/AdminNodes"));
const AdminDownloads = lazyWithExtraMessages(() => import("@/pages/AdminDownloads"));
const AdminHomeRows = lazyWithExtraMessages(() => import("@/pages/AdminHomeRows"));
const AdminRequestDiscover = lazyWithExtraMessages(() => import("@/pages/AdminRequestDiscover"));
const AdminCollections = lazyWithExtraMessages(() => import("@/pages/AdminCollections"));
const AdminPlaybackHistory = lazyWithExtraMessages(() => import("@/pages/AdminPlaybackHistory"));
const AdminInsights = lazyWithExtraMessages(() => import("@/pages/admin-insights/AdminInsights"));
const AdminMarkerHistory = lazyWithExtraMessages(() => import("@/pages/AdminMarkerHistory"));
const AdminMaintenance = lazyWithExtraMessages(() => import("@/pages/AdminMaintenance"));
const AdminBackups = lazyWithExtraMessages(() => import("@/pages/AdminBackups"));
const AdminBackupRestore = lazyWithExtraMessages(() => import("@/pages/AdminBackupRestore"));
const AdminApiKeys = lazyWithExtraMessages(() => import("@/pages/AdminApiKeys"));
const AdminSubtitles = lazyWithExtraMessages(() => import("@/pages/AdminSubtitles"));
const AdminUserDetail = lazyWithExtraMessages(() => import("@/pages/AdminUserDetail"));
const AdminTasks = lazyWithExtraMessages(() => import("@/pages/AdminTasks"));
const AdminTaskDetail = lazyWithExtraMessages(() => import("@/pages/AdminTaskDetail"));
const AdminPlugins = lazyWithExtraMessages(() => import("@/pages/AdminPlugins"));
const AdminPluginDetail = lazyWithExtraMessages(() => import("@/pages/AdminPluginDetail"));
const AdminHistoryImport = lazyWithExtraMessages(() => import("@/pages/AdminHistoryImport"));
const AdminRecommendations = lazyWithExtraMessages(() => import("@/pages/AdminRecommendations"));
const AdminTvChannels = lazyWithExtraMessages(() => import("@/pages/admin-tv/AdminTvChannels"));
const AdminTvChannelEditor = lazyWithExtraMessages(
  () => import("@/pages/admin-tv/AdminTvChannelEditor"),
);
const AdminTvCollections = lazyWithExtraMessages(
  () => import("@/pages/admin-tv/AdminTvCollections"),
);
const AdminTvCollectionDetail = lazyWithExtraMessages(
  () => import("@/pages/admin-tv/AdminTvCollectionDetail"),
);
const AdminTvSources = lazyWithExtraMessages(() => import("@/pages/admin-tv/live/AdminTvSources"));

const AdminTvSourceDetail = lazyWithExtraMessages(
  () => import("@/pages/admin-tv/live/AdminTvSourceDetail"),
);
const AdminTvGuideSourceDetail = lazyWithExtraMessages(
  () => import("@/pages/admin-tv/live/AdminTvGuideSourceDetail"),
);
const AdminPolicyLayout = lazyWithExtraMessages(
  () => import("@/pages/admin-policy/AdminPolicyLayout"),
);
const Recommendations = lazyWithExtraMessages(importRecommendations);
const RecommendationsSection = lazyWithExtraMessages(
  () => import("@/pages/RecommendationsSection"),
);
const Calendar = lazyWithExtraMessages(() => import("@/pages/Calendar"));
const Signup = lazy(() => import("@/pages/Signup"));
const InviteClaim = lazy(() => import("@/pages/InviteClaim"));
const PasswordReset = lazy(() => import("@/pages/PasswordReset"));
const SignInLink = lazy(() => import("@/pages/SignInLink"));
const ForgotPassword = lazy(() => import("@/pages/ForgotPassword"));
const ChoosePassword = lazy(() => import("@/pages/ChoosePassword"));
const HouseholdSetup = lazyWithExtraMessages(() => import("@/pages/HouseholdSetup"));
const TasteSeed = lazyWithExtraMessages(() => import("@/pages/TasteSeed"));
const AccessibilitySettings = lazyWithExtraMessages(
  () => import("@/pages/settings/AccessibilitySettings"),
);
const ProfilesSettings = lazyWithExtraMessages(() => import("@/pages/settings/ProfilesSettings"));
const LibrarySettings = lazyWithExtraMessages(() => import("@/pages/settings/LibrarySettings"));
const RequestsSettings = lazyWithExtraMessages(() => import("@/pages/settings/RequestsSettings"));
const HistoryImportSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/HistoryImportSettings"),
);
const WebhookSyncSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/WebhookSyncSettings"),
);
const WatchProvidersSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/WatchProvidersSettings"),
);
const SubtitleAppearanceSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/SubtitleAppearanceSettings"),
);
const HomeScreenSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/HomeScreenSettings"),
);
const TitlePagesSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/TitlePagesSettings"),
);
const PersonalizeSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/PersonalizeSettings"),
);
const ConnectAppsSettings = lazyWithExtraMessages(
  () => import("@/pages/settings/ConnectAppsSettings"),
);
const ApiKeysSettings = lazyWithExtraMessages(() => import("@/pages/settings/ApiKeysSettings"));
const InterfaceSettings = lazyWithExtraMessages(() => import("@/pages/settings/InterfaceSettings"));
const AccountSettings = lazyWithExtraMessages(() => import("@/pages/settings/AccountSettings"));
const WatchPartyHub = lazyWithExtraMessages(() => import("@/pages/watchtogether/WatchPartyHub"));
const WatchPartyInvite = lazyWithExtraMessages(
  () => import("@/pages/watchtogether/WatchPartyInvite"),
);
const WatchTogetherRoomPage = lazyWithExtraMessages(
  () => import("@/pages/watchtogether/WatchTogetherRoomPage"),
);
const WatchRoute = lazyWithExtraMessages(importWatchRoute);
const LiveTV = lazyWithExtraMessages(() => import("@/pages/tv/LiveTV"));
const TVWatch = lazyWithExtraMessages(() => import("@/pages/tv/TVWatch"));

/**
 * Chunks Home warms after its rows finish loading and every other page warms
 * once idle, except under Save-Data or on 2G. Home links straight into item
 * details, mostly
 * movies and series, which also need the lazy-route text; item pages lead into
 * people and recommendations. Other routes warm on hover, focus, or search
 * intent instead.
 */
const HOT_ROUTE_CHUNKS: readonly RouteChunkImport[] = [
  importItemDetail,
  ITEM_CONTENT_IMPORTS.movie,
  ITEM_CONTENT_IMPORTS.series,
  ensureExtraMessages,
  importRecommendations,
  importPersonDetail,
];

/** Announces route changes to screen readers via an aria-live region. */
function RouteAnnouncer() {
  const t = useT();
  const location = useLocation();
  const [announcement, setAnnouncement] = useState("");
  // Read at announce time, so a language change doesn't announce the page again.
  const fallbackText = t("web.common.shell.pageLoaded");
  const fallback = useRef(fallbackText);
  useEffect(() => {
    fallback.current = fallbackText;
  }, [fallbackText]);

  useEffect(() => {
    // Small delay so document.title has time to update via useDocumentTitle hooks
    const id = setTimeout(() => {
      setAnnouncement(document.title || fallback.current);
    }, 100);
    return () => clearTimeout(id);
  }, [location.pathname]);

  return (
    <div aria-live="assertive" role="status" className="sr-only">
      {announcement}
    </div>
  );
}

function ScrollRestorationManager() {
  useScrollRestoration();
  return null;
}

/**
 * A remote's Back key steps back a page; see `useRemoteBackKey`. Not on admin
 * or settings pages or the taste picker, which hold unsaved edits that Back
 * would discard.
 */
function RemoteBackKeyManager() {
  const { pathname } = useLocation();
  useRemoteBackKey(!/^\/(admin|settings|taste-seed)(\/|$)/.test(pathname));
  return null;
}

/** Lands a remote's focus on each page that opens; see `spatialNavigation`. */
function FocusLandingManager() {
  const { key } = useLocation();
  useEffect(() => pageOpened(), [key]);
  return null;
}

/**
 * Tracks history provenance and the direction the page is moving in. A leaf
 * rather than a call inside `AppShell`: the hook reads the location, and
 * subscribing `AppShell` to it would re-render the whole provider stack on
 * every navigation.
 */
function NavigationDirectionManager() {
  useNavigationDirection();
  return null;
}

/** Sends the person to sign in or choose a profile; they come back to this page if it is theirs. */
function LeavePage({ to }: { to: string }) {
  const location = useLocation();
  useEffect(() => setPageAside(location), [location]);
  return <Navigate to={leavePageTarget(to, location)} replace />;
}

function RequireAuth({ children }: { children: ReactNode }) {
  const t = useT();
  const { user, pendingPasswordChange, loading, setupLoading } = useAuth();
  // Setup status only decides where a signed-out visitor goes; a restored
  // session does not wait for it.
  if (loading || (setupLoading && !user)) {
    return (
      <div className="p-8" role="status" aria-live="polite">
        <span className="sr-only">{t("web.common.shell.loadingApplication")}</span>
        {t("web.ui.loading")}
      </div>
    );
  }
  // A temporary password confines the session to choosing a new one.
  if (pendingPasswordChange) return <LeavePage to={CHANGE_PASSWORD_PATH} />;
  if (!user) return <LeavePage to="/login" />;
  return <>{children}</>;
}

function SetupGate({ children }: { children: ReactNode }) {
  const t = useT();
  const { user, setupLoading, setupRequired } = useAuth();
  if (setupLoading && !user) {
    return (
      <div className="p-8" role="status" aria-live="polite">
        <span className="sr-only">{t("web.common.shell.loadingApplication")}</span>
        {t("web.ui.loading")}
      </div>
    );
  }
  if (setupRequired && !user) return <Navigate to="/setup" replace />;
  return <>{children}</>;
}

/**
 * Shows a page to the active profile. A page someone else was on, reached by
 * Back or a reload after the person changed, opens Home instead.
 */
function RequireProfile({ children }: { children: ReactNode }) {
  const { user, profile } = useAuth();
  const location = useLocation();
  const person = personId(user, profile);
  const someoneElses = person !== null && belongsToSomeoneElse(location, person);
  useLayoutEffect(() => {
    if (person !== null && !someoneElses) return showPage(location, person);
  }, [location, person, someoneElses]);
  if (!profile) return <LeavePage to="/profiles" />;
  if (someoneElses) return <Navigate to="/" replace />;
  return <>{children}</>;
}

export function RequireAdmin({ children }: { children: ReactNode }) {
  const actingAdmin = useIsActingAdmin();
  if (!actingAdmin) return <Navigate to="/" replace />;
  // The server keeps admin powers for a session with no profile only while no
  // profile on the account has a PIN or an access limit, so choose the
  // profile first rather than open the admin area onto refusals.
  return <RequireProfile>{children}</RequireProfile>;
}

function RequirePrimaryOrAdmin({ children }: { children: ReactNode }) {
  const actingAdmin = useIsActingAdmin();
  const { profile } = useCurrentProfile();
  if (!actingAdmin && profile?.is_primary !== true) {
    return <Navigate to="/" replace />;
  }
  return <>{children}</>;
}

/**
 * Guards a request page on the server's requests switch, and on the active
 * profile not being blocked from requests. `allowBlockedProfile` keeps the
 * hub open to a blocked profile, which may still list and cancel the
 * requests it made before the block. The sidebar can list Requests before the
 * server has answered, so nothing of the page mounts until it has, and a
 * status that failed to load offers a retry instead of leaving for Home.
 */
export function RequireRequestsEnabled({
  children,
  allowBlockedProfile = false,
}: {
  children: ReactNode;
  allowBlockedProfile?: boolean;
}) {
  const t = useT();
  const { access, status } = useRequestsAccess();
  const blocked = access === "blocked";
  const canRetry = status.isError && (access === "unknown" || blocked);
  const checkingBlockedTitle = blocked && !allowBlockedProfile && status.isFetching;
  if (!canRetry && (access === "unknown" || checkingBlockedTitle)) {
    return (
      <div className="p-8" role="status" aria-live="polite">
        <span className="sr-only">{t("web.common.shell.loadingRequestAvailability")}</span>
        {t("web.ui.loading")}
      </div>
    );
  }
  if (!canRetry && (access === "off" || (blocked && !allowBlockedProfile))) {
    return <Navigate to="/" replace />;
  }
  return (
    <>
      {canRetry && (
        <div className="flex flex-col items-start gap-3 p-8" role="alert">
          <p className="text-sm">{loadErrorDescription(status.error)}</p>
          <Button
            variant="outline"
            size="sm"
            disabled={status.isFetching}
            onClick={() => void status.refetch()}
          >
            {t("common.tryAgain")}
          </Button>
        </div>
      )}
      {(access === "allowed" || (blocked && allowBlockedProfile)) && children}
    </>
  );
}

/**
 * Guards the issue pages on reporting being on: turning it off takes the
 * reporter side away entirely, and the server refuses its reads too. A status
 * that failed to load is unknown, not off, so it offers a retry instead.
 */
function RequireIssuesEnabled({ children }: { children: ReactNode }) {
  const t = useT();
  const status = useIssueStatus();
  if (status.isLoading) {
    return (
      <div className="p-8" role="status" aria-live="polite">
        {t("web.ui.loading")}
      </div>
    );
  }
  if (status.isError && !status.data) {
    return (
      <div className="flex flex-col items-start gap-3 p-8" role="alert">
        <p className="text-sm">{loadErrorDescription(status.error)}</p>
        <Button variant="outline" size="sm" onClick={() => void status.refetch()}>
          {t("common.tryAgain")}
        </Button>
      </div>
    );
  }
  if (!canReportIssues(status.data)) return <Navigate to="/" replace />;
  return <>{children}</>;
}

/**
 * Puts this browser's push subscription on the current login once per sign-in
 * and profile, after the page's first content. A browser with no subscription
 * makes no request. Impersonation is skipped: its session is not the account
 * holder's, and the subscription would stop with it.
 */
function WebPushSubscriptionSync() {
  const { user, profile } = useAuth();
  const queryClient = useQueryClient();
  const contentLoaded = useCriticalContentLoaded();
  const userId = user && !user.impersonation ? user.id : null;
  const scope = notificationScope();
  const syncedScope = useRef<string | null>(null);
  useEffect(() => {
    if (userId == null || !profile || !contentLoaded) return;
    if (syncedScope.current === scope) return;
    syncedScope.current = scope;
    const authority = captureProfileRequestContext();
    if (!authority) return;
    syncWebPushSubscription(userId, authority)
      .then((registered) => {
        if (registered)
          void queryClient.invalidateQueries({
            queryKey: [...notificationKeys.webPushSubscriptions(), scope],
            exact: true,
          });
      })
      // Nothing to show: the next page load tries again.
      .catch(() => undefined);
  }, [userId, profile, contentLoaded, scope, queryClient]);
  return null;
}

/**
 * Clears user-scoped query caches on profile switch or sign-out. An account
 * change clears in AuthProvider, before the new account renders.
 */
export function QueryCacheManager() {
  const { user, profile } = useAuth();
  const qc = useQueryClient();
  const hadUser = useRef(false);
  const prevProfileId = useRef(profile?.id);

  useEffect(() => {
    if (!user) {
      // Only a real sign-out drops the cache. Boot starts with no user while
      // the session restores, and clearing then would discard the reads the
      // shell already started and send them again.
      if (hadUser.current) qc.clear();
      hadUser.current = false;
      prevProfileId.current = undefined;
      return;
    }
    hadUser.current = true;
    if (prevProfileId.current && prevProfileId.current !== profile?.id) {
      qc.removeQueries({ queryKey: ["favorites"] });
      qc.removeQueries({ queryKey: ["watchlist"] });
      qc.removeQueries({ queryKey: ["notInterested"] });
      qc.removeQueries({ queryKey: ["history"] });
      qc.removeQueries({ queryKey: ["collections"] });
      qc.removeQueries({ queryKey: ["libraryPlaybackPreferences"] });
      qc.removeQueries({ queryKey: ["progress"] });
      qc.removeQueries({ queryKey: ["sections"] });
      // Home rows poster peeks (lib/homeRows/peek) show rows as the profile sees them.
      qc.removeQueries({ queryKey: ["home-row-peek"] });
      qc.removeQueries({ queryKey: ["calendar"] });
      qc.removeQueries({ queryKey: ["requests"] });
      qc.removeQueries({ queryKey: ["issues"] });
      qc.removeQueries({ queryKey: ["notifications"] });
      // Recommendation rows include per-profile user_state (is_favorite, etc.);
      // the taste-seed picker depends on this for pre-selection.
      qc.removeQueries({ queryKey: ["recommendations"] });
    }
    prevProfileId.current = profile?.id;
  }, [user, profile?.id, qc]);

  return null;
}

function AppChrome() {
  const t = useT();
  const { user, isImpersonating, endImpersonation } = useAuth();
  const navigate = useNavigate();
  const [returnTo, setReturnTo] = useState<string | null>(null);

  // Runs once the administrator's session is on screen. The page left sends
  // them to the picker in that same commit; going right after it makes the
  // picker lead back to where they started.
  useEffect(() => {
    if (returnTo === null) return;
    queueMicrotask(() => {
      setReturnTo(null);
      void navigate(returnTo, { replace: true });
    });
  }, [returnTo, navigate]);

  if (!user?.impersonation || !isImpersonating) {
    return null;
  }

  async function handleEndImpersonation() {
    const returnPath = loadStoredImpersonationAdminSession()?.returnPath ?? "/admin/users";

    try {
      if (await endImpersonation()) setReturnTo(returnPath);
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : t("web.common.shell.endImpersonationFailed"),
      );
    }
  }

  return (
    <ImpersonationBanner
      userName={user.username}
      impersonatorName={user.impersonation.impersonator_username}
      onEnd={handleEndImpersonation}
    />
  );
}

function LegacySearchRedirect() {
  const [searchParams] = useSearchParams();
  return <Navigate to={buildQueryCatalogHref(searchParams.get("q") ?? undefined)} replace />;
}

function LegacyBrowseRedirect() {
  const [searchParams] = useSearchParams();
  const href = buildLegacyBrowseCatalogHref(searchParams);

  if (!href) {
    return <Navigate to={buildQueryCatalogHref()} replace />;
  }

  return <Navigate to={href} replace />;
}

function LegacyWebhookSyncRedirect() {
  const { search } = useLocation();
  return <Navigate to={buildLegacyWebhookSyncRedirectTarget(search)} replace />;
}

function LegacyPersonalCatalogRedirect({
  source,
}: {
  source: "favorites" | "watchlist" | "history";
}) {
  return <Navigate to={buildPersonalCatalogHref(source)} replace />;
}

function LegacyUserCollectionRedirect() {
  const { id } = useParams<{ id: string }>();
  const location = useLocation();

  if (!id) {
    return <Navigate to="/collections" replace />;
  }

  return (
    <Navigate
      to={buildUserCollectionCatalogHref(
        id,
        new URLSearchParams(location.search).get("title") ?? undefined,
      )}
      replace
    />
  );
}

// Re-renders the entire routed page tree when the date/time format
// preference changes, so pages formatting dates via lib/datetime module state
// pick up the new preference without per-component subscriptions.
function ReactiveAppRoutes() {
  useDateTimeFormat();
  return <AppRoutes />;
}

function UICustomizedLayout({ children }: { children: ReactNode }) {
  return (
    <UICustomizationProvider>
      <MetadataActionProvider>
        <Layout>{children}</Layout>
      </MetadataActionProvider>
    </UICustomizationProvider>
  );
}

function AppRoutes() {
  return (
    <Routes>
      <Route path="/login" element={<Login />} />
      <Route path="/login/oauth-complete" element={<OAuthComplete />} />
      <Route path="/activate" element={<ActivateDevice />} />
      <Route path="/setup" element={<SetupWizard />} />
      <Route path="/setup/ready" element={<SetupWizard ready />} />
      <Route path="/signup" element={<Signup />} />
      {/* The link's token is out of the address by now; see lib/linkToken. */}
      <Route path="/invite" element={<InviteClaim />} />
      <Route path="/reset-password" element={<PasswordReset />} />
      <Route path="/sign-in-link" element={<SignInLink />} />
      <Route path="/forgot-password" element={<ForgotPassword />} />
      <Route path={CHANGE_PASSWORD_PATH} element={<ChoosePassword />} />
      {/* Shared Watch Party links: offers the native app on phones, else forwards to /rooms. */}
      <Route path="/rooms/join" element={<WatchPartyInvite />} />
      <Route path="/household-setup" element={<HouseholdSetup />} />
      <Route
        path="/*"
        element={
          <SetupGate>
            <RequireAuth>
              <Routes>
                <Route path="/profiles" element={<Profiles />} />
                <Route
                  path="/taste-seed"
                  element={
                    <RequireProfile>
                      <TasteSeed />
                    </RequireProfile>
                  }
                />
                <Route
                  path="/watch/:id"
                  element={
                    <RequireProfile>
                      <WatchRoute />
                    </RequireProfile>
                  }
                />
                {/* A tuned channel fills the screen, like /watch; with no id it
                    opens the channel this device tuned last. */}
                <Route
                  path={`${LIVE_WATCH_PATH}/:channelId?`}
                  element={
                    <RequireProfile>
                      <TVWatch />
                    </RequireProfile>
                  }
                />
                <Route
                  path="/reader/ebook/:contentId"
                  element={
                    <RequireProfile>
                      <EbookReader />
                    </RequireProfile>
                  }
                />
                {/* Admin area — own layout; RequireAdmin needs a selected profile */}
                <Route
                  path="/admin/*"
                  element={
                    <RequireAdmin>
                      <AdminLayout />
                    </RequireAdmin>
                  }
                >
                  <Route index element={<AdminDashboard />} />
                  <Route path="activity" element={<LegacyAdminActivityRedirect />} />
                  <Route path="logs" element={<AdminLogs />} />
                  <Route path="diagnostics" element={<AdminDiagnostics />} />
                  <Route path="libraries" element={<AdminLibraries />} />
                  <Route path="maintenance" element={<AdminMaintenance />} />
                  <Route path="backups" element={<AdminBackups />} />
                  <Route path="backups/:id/restore" element={<AdminBackupRestore />} />
                  <Route
                    path="backups/uploads/:uploadId/restore"
                    element={<AdminBackupRestore />}
                  />
                  <Route path="collections" element={<AdminCollections />} />
                  {/* One page from /new to /:id/edit, so Create keeps the editor mounted. */}
                  <Route element={<CollectionEditorPage scope="server" />}>
                    <Route path="collections/new" />
                    <Route path="collections/:id/edit" />
                  </Route>
                  <Route path="requests" element={<AdminRequests />} />
                  <Route path="requests/discover" element={<AdminRequestDiscover />} />
                  <Route path="issues" element={<AdminIssues />} />
                  <Route path="autoscan" element={<AdminAutoscan />} />
                  <Route path="autoscan/activity" element={<AdminAutoscanActivity />} />
                  <Route path="history" element={<AdminPlaybackHistory />} />
                  <Route path="insights" element={<AdminInsights />} />
                  <Route path="marker-history" element={<AdminMarkerHistory />} />
                  <Route path="history-import" element={<AdminHistoryImport />} />
                  <Route path="users" element={<AdminUsers />} />
                  <Route path="users/:id" element={<AdminUserDetail />} />
                  <Route path="access-groups" element={<AdminAccessGroups />} />
                  <Route path="access-groups/:id" element={<AdminAccessGroups />} />
                  <Route path="devices" element={<AdminDevices />} />
                  <Route path="devices/:userId/:deviceId" element={<AdminDevices />} />
                  <Route path="nodes" element={<AdminNodes />} />
                  <Route path="downloads" element={<AdminDownloads />} />
                  <Route path="sections" element={<AdminHomeRows />} />
                  <Route path="home-rows" element={<LegacyAdminHomeRowsRedirect />} />
                  <Route path="plugins" element={<AdminPlugins />} />
                  <Route path="plugins/:pluginId" element={<AdminPluginDetail />} />
                  <Route path="settings/*" element={<AdminSettingsLayout />} />
                  <Route path="policy" element={<AdminPolicyLayout />} />
                  <Route path="recommendations" element={<AdminRecommendations />} />
                  <Route path="api-keys" element={<AdminApiKeys />} />
                  <Route path="live/channels" element={<AdminTvChannels />} />
                  {/* One page from /new to /:id, so Create keeps the builder mounted. */}
                  <Route element={<AdminTvChannelEditor />}>
                    <Route path="live/channels/new" />
                    <Route path="live/channels/:id" />
                  </Route>
                  <Route path="live/collections" element={<AdminTvCollections />} />
                  <Route path="live/collections/:id" element={<AdminTvCollectionDetail />} />
                  <Route path="live/sources" element={<AdminTvSources />} />
                  <Route path="live/sources/:id" element={<AdminTvSourceDetail />} />
                  <Route path="live/guide-sources/:id" element={<AdminTvGuideSourceDetail />} />
                  <Route path="subtitles" element={<AdminSubtitles />} />
                  <Route path="tasks" element={<AdminTasks />} />
                  <Route path="tasks/:key" element={<AdminTaskDetail />} />
                  <Route path="stats" element={<Navigate to="/admin" replace />} />
                  <Route path="*" element={<Navigate to="/admin" replace />} />
                </Route>
                {/* Account credentials are reachable by admins before profile selection. */}
                <Route
                  path="/settings/account"
                  element={
                    <RequirePrimaryOrAdmin>
                      <UICustomizedLayout>
                        <SettingsLayout />
                      </UICustomizedLayout>
                    </RequirePrimaryOrAdmin>
                  }
                >
                  <Route index element={<AccountSettings />} />
                </Route>
                <Route
                  path="/settings/sessions"
                  element={
                    <RequirePrimaryOrAdmin>
                      <UICustomizedLayout>
                        <SettingsLayout />
                      </UICustomizedLayout>
                    </RequirePrimaryOrAdmin>
                  }
                >
                  <Route index element={<SignedInSessions />} />
                </Route>
                {/* Remaining settings use profile-scoped values and require a profile. */}
                <Route
                  path="/settings/*"
                  element={
                    <RequireProfile>
                      <UICustomizedLayout>
                        <SettingsLayout />
                      </UICustomizedLayout>
                    </RequireProfile>
                  }
                >
                  <Route index element={null} />
                  {/* Theme choice moved to the admin; date and time formats live on
                      Accessibility. Keep the old paths landing somewhere useful. */}
                  <Route
                    path="appearance"
                    element={<Navigate to="/settings/accessibility" replace />}
                  />
                  <Route
                    path="theme-editor"
                    element={<Navigate to="/settings/accessibility" replace />}
                  />
                  <Route path="interface" element={<InterfaceSettings />} />
                  <Route path="accessibility" element={<AccessibilitySettings />} />
                  <Route path="playback" element={<PlaybackSettings />} />
                  <Route
                    path="profiles"
                    element={
                      <RequirePrimaryOrAdmin>
                        <ProfilesSettings />
                      </RequirePrimaryOrAdmin>
                    }
                  />
                  <Route path="libraries" element={<LibrarySettings />} />
                  <Route path="history-import" element={<HistoryImportSettings />} />
                  <Route path="plex-webhooks" element={<LegacyWebhookSyncRedirect />} />
                  <Route
                    path="webhook-sync"
                    element={
                      <RequirePrimaryOrAdmin>
                        <WebhookSyncSettings />
                      </RequirePrimaryOrAdmin>
                    }
                  />
                  <Route path="watch-providers" element={<WatchProvidersSettings />} />
                  <Route path="subtitle-appearance" element={<SubtitleAppearanceSettings />} />
                  <Route path="home-screen" element={<HomeScreenSettings />} />
                  {/* Card overlays merged into Navigation & Cards. */}
                  <Route
                    path="card-overlays"
                    element={<Navigate to="/settings/interface" replace />}
                  />
                  <Route path="title-pages" element={<TitlePagesSettings />} />
                  <Route path="personalize" element={<PersonalizeSettings />} />
                  <Route path="requests" element={<RequestsSettings />} />
                  <Route path="devices" element={<DeviceSettings />} />
                  <Route path="notifications" element={<NotificationsSettings />} />
                  <Route path="your-data" element={<YourDataSettings />} />
                  <Route path="connect-apps" element={<ConnectAppsSettings />} />
                  <Route path="api-keys" element={<ApiKeysSettings />} />
                  <Route path="*" element={<Navigate to="/settings/playback" replace />} />
                </Route>
                <Route
                  path="/*"
                  element={
                    <RequireProfile>
                      <UICustomizedLayout>
                        <Routes>
                          <Route
                            path="/"
                            element={
                              <OnboardingGate>
                                <Home routesToPrefetch={HOT_ROUTE_CHUNKS} />
                              </OnboardingGate>
                            }
                          />
                          <Route path="/catalog" element={<Catalog />} />
                          <Route path="/library/:libraryId" element={<LibraryPage />} />
                          <Route path="/search" element={<LegacySearchRedirect />} />
                          <Route path="/browse" element={<LegacyBrowseRedirect />} />
                          <Route path="/item/:id" element={<ItemDetail />} />
                          <Route path="/person/:id" element={<PersonDetail />} />
                          <Route path="/box-sets/:id" element={<BoxSetPage />} />
                          <Route path="/rooms" element={<WatchPartyHub />} />
                          <Route path={LIVE_PATH} element={<LiveTV />} />
                          <Route path="/rooms/:roomId" element={<WatchTogetherRoomPage />} />
                          <Route
                            path="/favorites"
                            element={<LegacyPersonalCatalogRedirect source="favorites" />}
                          />
                          <Route
                            path="/watchlist"
                            element={<LegacyPersonalCatalogRedirect source="watchlist" />}
                          />
                          <Route
                            path="/history"
                            element={<LegacyPersonalCatalogRedirect source="history" />}
                          />
                          <Route path="/collections" element={<Collections />} />
                          <Route element={<CollectionEditorPage scope="personal" />}>
                            <Route path="/collections/new" />
                            <Route path="/collections/:id/edit" />
                          </Route>
                          <Route
                            path="/collections/:id"
                            element={<LegacyUserCollectionRedirect />}
                          />
                          <Route
                            path="/requests"
                            element={
                              <RequireRequestsEnabled allowBlockedProfile>
                                <Requests />
                              </RequireRequestsEnabled>
                            }
                          />
                          <Route
                            path="/requests/:mediaType/:tmdbId"
                            element={<LegacyRequestDetailRedirect />}
                          />
                          <Route
                            path="/title/:mediaType/:tmdbId"
                            element={
                              <RequireRequestsEnabled>
                                <TitleDetail />
                              </RequireRequestsEnabled>
                            }
                          />
                          <Route
                            path="/requests/discover/:section"
                            element={
                              <RequireRequestsEnabled>
                                <RequestDiscoverSection />
                              </RequireRequestsEnabled>
                            }
                          />
                          <Route
                            path="/requests/browse/studio/:slug"
                            element={
                              <RequireRequestsEnabled>
                                <RequestBrowse kind="studio" />
                              </RequireRequestsEnabled>
                            }
                          />
                          <Route
                            path="/requests/browse/network/:slug"
                            element={
                              <RequireRequestsEnabled>
                                <RequestBrowse kind="network" />
                              </RequireRequestsEnabled>
                            }
                          />
                          <Route
                            path="/requests/browse/genre/:slug"
                            element={
                              <RequireRequestsEnabled>
                                <RequestBrowse kind="genre" />
                              </RequireRequestsEnabled>
                            }
                          />
                          <Route path="/recommendations" element={<Recommendations />} />
                          <Route
                            path="/recommendations/section/:kind"
                            element={<RecommendationsSection />}
                          />
                          <Route
                            path="/recommendations/section/:kind/:key"
                            element={<RecommendationsSection />}
                          />
                          <Route path="/calendar" element={<Calendar />} />
                          <Route path="/notifications" element={<Notifications />} />
                          <Route
                            path="/issues"
                            element={
                              <RequireIssuesEnabled>
                                <Issues />
                              </RequireIssuesEnabled>
                            }
                          />
                          <Route
                            path="/issues/:id"
                            element={
                              <RequireIssuesEnabled>
                                <IssueDetail />
                              </RequireIssuesEnabled>
                            }
                          />
                          {/* Retired second profile Home editor; keep old links working. */}
                          <Route
                            path="/profile/customize-home"
                            element={<Navigate to="/settings/home-screen" replace />}
                          />
                          <Route path="*" element={<Navigate to="/" replace />} />
                        </Routes>
                      </UICustomizedLayout>
                    </RequireProfile>
                  }
                />
              </Routes>
            </RequireAuth>
          </SetupGate>
        }
      />
    </Routes>
  );
}

function RealtimeEventChannels() {
  const actingAdmin = useIsActingAdmin();

  useEventChannel("catalog");
  useEventChannel("user_state");
  // Subscribes user_settings and invalidates the canonical value queries, so a
  // setting changed on another device (or by an admin) reaches this tab.
  useSettingValuesRealtime();
  // Profile-scoped; the server rejects the subscription until the connection
  // is bound to a profile via the websocket ticket, which is harmless.
  useEventChannel("notifications");
  // Profile-scoped too. Subscribed everywhere, so the Live TV entry follows
  // an administrator turning TV channels on or off.
  useTVRealtime();

  return actingAdmin ? <AdminRealtimeEventChannels /> : null;
}

function AdminRealtimeEventChannels() {
  useEventChannel("jobs");
  useEventChannel("sessions");
  useEventChannel("tasks");
  useEventChannel("scans");
  useEventChannel("settings");
  useEventChannel("download_preparations");
  useEventChannel("downloads");
  // Subscribe immediately. Only the optional list and its timers can wait.
  const rowsSettled = useCriticalContentLoaded("rows-settled");
  if (!rowsSettled) return null;
  // A background helper on every page: if its chunk fails to load, go without
  // it rather than take the page down.
  return (
    <LocalErrorBoundary>
      <Suspense fallback={null}>
        <AdminDownloadPreparationsRefresh />
      </Suspense>
    </LocalErrorBoundary>
  );
}

function PlaybackCapabilityPrewarmer() {
  const { user } = useAuth();
  const isAuthenticated = Boolean(user);
  useEffect(() => {
    void import("@/player/hooks/useCodecDetection")
      .then(({ prewarmCodecDetection }) => prewarmCodecDetection())
      .catch(() => {
        // The watch page imports the same module and probes on its own, so a
        // failed warm-up only costs that probe's wait when playback starts.
      });
  }, []);
  useEffect(() => {
    // A page closed mid-playback leaves its disk buffer behind. Signed in or
    // not: signing out in one tab removes what another left.
    return scheduleWhenIdle(() => {
      void import("@/player/diskBuffer/segmentStore")
        .then(({ deleteAbandonedStores }) => deleteAbandonedStores())
        .catch(() => {});
    });
  }, [isAuthenticated]);
  useEffect(() => {
    // The browser decoder probe can start a GPU process and compile shaders,
    // which takes seconds on some drivers. Only a signed-in session can play,
    // so the login screen never pays for it, and it waits for an idle moment
    // rather than competing with the first paint.
    if (!isAuthenticated) return;
    return scheduleWhenIdle(() => {
      void Promise.all([import("@/player/engine/settings"), import("@/player/engine/capabilities")])
        .then(([{ isBrowserDecodingEnabled }, { probeEngineCapabilities }]) => {
          if (isBrowserDecodingEnabled()) {
            return probeEngineCapabilities();
          }
          return null;
        })
        .catch(() => {
          // The watch page probes on mount if idle warm-up failed.
        });
    });
  }, [isAuthenticated]);
  return null;
}

/**
 * Keeps a connection speed reading for Auto quality, so it can tell a
 * 4K-capable link from a slow one. Signed-out screens stay quiet; once a
 * profile is active, the app reads what the server keeps for this connection
 * and runs the quick test only when no reading proves the link (see
 * bandwidth-probe.ts). The reads are profile-scoped, and the test's target
 * follows the profile's libraries, so a profile switch starts over.
 */
export function BandwidthProbePrewarmer() {
  const { user, profile } = useAuth();
  const contentLoaded = useCriticalContentLoaded();
  const profileId = user && contentLoaded ? profile?.id : undefined;
  useEffect(() => {
    if (!profileId) return;
    let cancelled = false;
    let cleanup: (() => void) | undefined;
    void import("@/player/bandwidth-probe")
      .then(({ scheduleBandwidthProbe }) => {
        if (!cancelled) cleanup = scheduleBandwidthProbe();
      })
      .catch(() => {
        // Without a measurement Auto plans from the device and source alone.
      });
    return () => {
      cancelled = true;
      cleanup?.();
    };
  }, [profileId]);
  return null;
}

/**
 * Reads which artwork widths the server takes once the first screen has its
 * content, so the read never queues ahead of it. The answer is kept for the
 * next visit, which sizes its first screen from it at once.
 */
function ArtworkCapabilityReader() {
  const { user } = useAuth();
  const isAuthenticated = Boolean(user);
  const contentLoaded = useCriticalContentLoaded();
  useEffect(() => {
    if (!isAuthenticated || !contentLoaded) return;
    const controller = new AbortController();
    void loadImageCapabilities(controller.signal);
    return () => controller.abort();
  }, [isAuthenticated, contentLoaded]);
  return null;
}

/**
 * Warms the hot route chunks on every page but Home, which warms them itself
 * once its rows have loaded.
 */
export function RouteChunkPrewarmer({
  imports = HOT_ROUTE_CHUNKS,
}: {
  imports?: readonly RouteChunkImport[];
}) {
  const { user, profile } = useAuth();
  const queryClient = useQueryClient();
  // The profile picker leads to Home, so nothing is warmed before a choice.
  const wanted = useLocation().pathname !== "/" && Boolean(user && profile);
  useEffect(() => {
    if (!wanted) return;
    return prefetchRoutes(imports, queryClient, () => window.location.pathname !== "/");
  }, [imports, queryClient, wanted]);
  return null;
}

/**
 * Everything that used to sit directly inside `<BrowserRouter>`: providers,
 * app-wide chrome, and the routed page tree behind one Suspense boundary.
 *
 * `RouterProvider` takes no children, so this is the data router's single root
 * layout route. Nothing was hoisted above the router: ErrorBoundary,
 * RealtimeEventsProvider and WatchPlaybackProvider all read the location or
 * navigate, and the providers that need nothing from the router sit above those
 * in the chain — so splitting the stack would reorder providers for no gain.
 * The element below is created once at module scope, so React skips
 * re-rendering this subtree on navigation exactly as it did when the tree hung
 * off `<BrowserRouter>`.
 */
function AppShell() {
  return (
    <AuthProvider>
      <QueryClientProvider client={queryClient}>
        <ErrorBoundary>
          <BrandingProvider>
            <ThemeProvider>
              <LocaleProvider>
                <DateTimeFormatProvider>
                  <WatchPlaybackProvider>
                    <AudiobookPlaybackProvider>
                      <RealtimeEventsProvider>
                        <PlaybackCapabilityPrewarmer />
                        <RouteChunkPrewarmer />
                        <BandwidthProbePrewarmer />
                        <ArtworkCapabilityReader />
                        <WebPushSubscriptionSync />
                        <RealtimeEventChannels />
                        <ScrollRestorationManager />
                        <RemoteBackKeyManager />
                        <FocusLandingManager />
                        <NavigationDirectionManager />
                        <RouteAnnouncer />
                        <QueryCacheManager />
                        <AppChrome />
                        <Suspense fallback={<RouteLoading />}>
                          <Outlet />
                        </Suspense>
                        <WatchPlaybackHost />
                        <WatchPlaybackBar />
                        <Toaster />
                      </RealtimeEventsProvider>
                    </AudiobookPlaybackProvider>
                  </WatchPlaybackProvider>
                </DateTimeFormatProvider>
              </LocaleProvider>
            </ThemeProvider>
          </BrandingProvider>
        </ErrorBoundary>
      </QueryClientProvider>
    </AuthProvider>
  );
}

/**
 * A data router is what makes navigation blockable (`useBlocker`, used by
 * `UnsavedChangesGuard` to protect staged settings edits) — that is the whole
 * reason for `createBrowserRouter` here. The route tree itself stays
 * declarative below the root: the splat child hands off to `<Routes>`, whose
 * descendant routes match from `/` because a splat contributes nothing to the
 * pathname base.
 */
const appRoutes = createRoutesFromElements(
  <Route element={<AppShell />}>
    <Route path="*" element={<ReactiveAppRoutes />} />
  </Route>,
);

export default function App() {
  // Per-App-instance rather than a module-scope singleton: a router captures
  // the current history the moment it is built, and tests render App more than
  // once against different entries.
  const [router] = useState(() => {
    const router = createBrowserRouter(appRoutes);
    router.subscribe(({ location }) => {
      // Back to someone else's page: the guard sends this person Home, but only
      // once the page would render. Until then their address would show.
      if (!markEntry(location)) {
        queueMicrotask(() => void router.navigate("/", { replace: true }));
      }
    });
    // Back and Forward can replay transitions remembered before a reload or
    // resize. Those navigations bypass the link and navigate helpers.
    const subscribe = router.subscribe.bind(router);
    router.subscribe = (listener) =>
      subscribe((state, options) => {
        if (options.viewTransitionOpts && !canUsePageTransitions()) {
          listener(state, { ...options, viewTransitionOpts: undefined });
        } else {
          listener(state, options);
        }
      });
    return router;
  });

  return <RouterProvider router={router} />;
}
