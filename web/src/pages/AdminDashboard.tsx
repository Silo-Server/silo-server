import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import { useCallback, useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import { AdminSectionCommandDialog } from "@/components/AdminSectionCommandDialog";
import { DashboardGrid } from "@/components/admin/dashboard/DashboardGrid";
import { useDashboardLayout } from "@/components/admin/dashboard/useDashboardLayout";
import {
  adminStatsKey,
  fetchAdminStats,
  useAdminSessions,
  useAdminStats,
} from "@/hooks/queries/admin/stats";
import { markAdminInsightsRefresh } from "@/hooks/queries/admin/insights";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import { useSubtitleJobCapability } from "@/hooks/queries/admin/subtitleJobs";
import { usePolicyCapability } from "@/hooks/queries/admin/policy";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import { useAdminLibraries, useScanAllLibraries } from "@/hooks/queries/admin/libraries";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { LayoutDashboard, Plus, RefreshCw, ScanLine, TriangleAlert } from "lucide-react";
import { type QueryClient, useQueryClient } from "@tanstack/react-query";
import { adminKeys } from "@/hooks/queries/keys";
import { usePageActivity } from "@/hooks/usePageActivity";
import { buildAdminCommandNavSections } from "@/lib/adminNavigation";
import { SettingsAttention } from "@/components/admin/SettingsAttention";
import { useSettingsAttentionDismissals } from "@/hooks/admin/useSettingsAttentionDismissals";
import { formatLocale } from "@/lib/appLocale";
import { useT, type Translate } from "@/i18n";

// Query prefixes the dashboard's stats/sessions/libraries/users refetch does
// not already cover. Widgets fetch these themselves, so Refresh only has to
// mark them stale; mounted widgets refetch, hidden ones stay cheap.
const DASHBOARD_WIDGET_QUERY_PREFIXES = [
  adminKeys.dashboardTimeseriesRoot(),
  adminKeys.playbackActivityRoot(),
  adminKeys.downloadsStatsRoot(),
  adminKeys.apiClientsRoot(),
  adminKeys.serverStatus(),
  adminKeys.systemResources(),
  adminKeys.nodes(),
  adminKeys.autoscanStatus(),
  adminKeys.autoscanScansRoot(),
  adminKeys.operationalLogsRoot(),
];

// Refreshes can overlap (a slow automatic one, then a resume or a Refresh
// click, possibly from a dashboard opened again after leaving it), and their
// stats can answer out of order. Each refresh takes a number when it starts,
// and its stats apply only if no later-started refresh has applied its own.
// The numbers live with the query client because that is the cache every
// dashboard mount writes to.
const dashboardRefreshOrders = new WeakMap<QueryClient, { started: number; applied: number }>();

function dashboardRefreshOrder(queryClient: QueryClient) {
  let order = dashboardRefreshOrders.get(queryClient);
  if (!order) {
    order = { started: 0, applied: 0 };
    dashboardRefreshOrders.set(queryClient, order);
  }
  return order;
}

const REFRESH_SPINNER_MIN_VISIBLE_MS = 1_000;
const DASHBOARD_AUTO_REFRESH_MS = 60_000;
const RELATIVE_UPDATED_LABEL_TICK_MS = 30_000;

export default function AdminDashboard() {
  const t = useT();
  const queryClient = useQueryClient();
  const statsQuery = useAdminStats();
  const sessionsQuery = useAdminSessions();
  const librariesQuery = useAdminLibraries();
  const usersQuery = useAdminUsers();
  const { data: adminInstallations } = useAdminPluginInstallations();
  const policyCapability = usePolicyCapability();
  const { available: subtitleJobsAvailable } = useSubtitleJobCapability();
  const scanAll = useScanAllLibraries();
  const pageActivity = usePageActivity();
  const layout = useDashboardLayout();
  const manualRefreshStartedAtRef = useRef<number | null>(null);
  const wasDashboardPollingPausedRef = useRef(!pageActivity.canPollDashboard);
  const [isManualRefreshPending, setIsManualRefreshPending] = useState(false);
  const [lastDashboardUpdatedAt, setLastDashboardUpdatedAt] = useState<number | null>(null);
  const [relativeUpdatedNow, setRelativeUpdatedNow] = useState(() => Date.now());
  const [isAddPanelOpen, setIsAddPanelOpen] = useState(false);

  const libraries = librariesQuery.data ?? [];
  const { refetch: refetchSessions } = sessionsQuery;
  const { refetch: refetchLibraries } = librariesQuery;
  const { refetch: refetchUsers } = usersQuery;
  const hasDashboardData =
    statsQuery.data !== undefined &&
    sessionsQuery.data !== undefined &&
    librariesQuery.data !== undefined &&
    usersQuery.data !== undefined;
  const hasStaleDashboardData =
    statsQuery.isStale || sessionsQuery.isStale || librariesQuery.isStale || usersQuery.isStale;
  const dashboardDataUpdatedAt = Math.max(
    statsQuery.dataUpdatedAt,
    sessionsQuery.dataUpdatedAt,
    librariesQuery.dataUpdatedAt,
    usersQuery.dataUpdatedAt,
  );
  const lastUpdatedLabel = lastDashboardUpdatedAt
    ? formatRelativeUpdatedLabel(t, relativeUpdatedNow, lastDashboardUpdatedAt)
    : null;
  const settingsAttention = useSettingsAttentionDismissals();
  const adminSearchSections = useMemo(
    () =>
      buildAdminCommandNavSections(adminInstallations, {
        policyEditorAvailable: policyCapability.data?.editor_available === true,
        subtitleJobsAvailable,
      }),
    [adminInstallations, policyCapability.data?.editor_available, subtitleJobsAvailable],
  );

  useEffect(() => {
    if (!lastDashboardUpdatedAt) {
      return;
    }

    const interval = window.setInterval(() => {
      setRelativeUpdatedNow(Date.now());
    }, RELATIVE_UPDATED_LABEL_TICK_MS);

    return () => {
      window.clearInterval(interval);
    };
  }, [lastDashboardUpdatedAt]);

  useEffect(() => {
    if (hasDashboardData && dashboardDataUpdatedAt > 0) {
      setLastDashboardUpdatedAt(dashboardDataUpdatedAt);
    }
  }, [dashboardDataUpdatedAt, hasDashboardData]);

  const refreshDashboard = useCallback(
    // freshInsights is for the Refresh button only: it asks the server to
    // drop its cached Insights, where a catch-up on returning to the page
    // takes what the server's cache serves.
    async ({ manual, freshInsights = false }: { manual: boolean; freshInsights?: boolean }) => {
      const profileContext = captureProfileRequestContext();
      if (!profileContext) return;
      const order = dashboardRefreshOrder(queryClient);
      const sequence = ++order.started;
      if (manual) {
        manualRefreshStartedAtRef.current = Date.now();
        setIsManualRefreshPending(true);
      }
      try {
        if (freshInsights) markAdminInsightsRefresh();
        await Promise.all([
          queryClient.invalidateQueries({ queryKey: adminKeys.stats(), refetchType: "none" }),
          queryClient.invalidateQueries({ queryKey: adminKeys.sessions(), refetchType: "none" }),
          queryClient.invalidateQueries({ queryKey: adminKeys.libraries(), refetchType: "none" }),
          queryClient.invalidateQueries({ queryKey: adminKeys.users(), refetchType: "none" }),
          // Widgets that own their own data: invalidate by prefix so every
          // window variant is covered, and let the default refetchType refetch
          // the ones actually mounted. Nothing here is refetched by hand — the
          // widget's own hook does that when its query goes stale.
          ...DASHBOARD_WIDGET_QUERY_PREFIXES.map((queryKey) =>
            queryClient.invalidateQueries({ queryKey }),
          ),
          // Insights-backed widgets pace themselves (dashboardInsightsInterval);
          // only a refresh the admin asked for, or a return to the tab, re-reads
          // them. The Refresh button also asks the server for fresh data:
          // otherwise it serves its cached copy while it refreshes in the
          // background.
          ...(manual
            ? [queryClient.invalidateQueries({ queryKey: adminKeys.insightsRoot() })]
            : []),
        ]);
        const nextStats = await fetchAdminStats({ refresh: true, profileContext });
        const statsKey = adminStatsKey(profileContext);
        // A refresh that won't write touches nothing, not even another read.
        const superseded = () =>
          !isCapturedProfileAuthorityActive(profileContext) || sequence < order.applied;
        if (superseded()) return;
        // setQueryData doesn't stop the stats query's own read. One still in
        // flight (after a realtime event, say) may have been answered from the
        // server's older cached stats, and would put them back over these. It
        // is cancelled, and read again once these are written, so an event
        // that started it isn't lost.
        const readInFlight = queryClient.getQueryState(statsKey)?.fetchStatus === "fetching";
        if (readInFlight) await queryClient.cancelQueries({ queryKey: statsKey, exact: true });
        const readAgain = () => {
          if (readInFlight) void queryClient.invalidateQueries({ queryKey: statsKey, exact: true });
        };
        if (superseded()) {
          readAgain();
          return;
        }
        order.applied = sequence;
        queryClient.setQueryData(statsKey, nextStats);
        readAgain();
        await Promise.all([refetchSessions(), refetchLibraries(), refetchUsers()]);
        const refreshedAt = Date.now();
        setLastDashboardUpdatedAt(refreshedAt);
        setRelativeUpdatedNow(refreshedAt);
      } finally {
        if (manual) {
          const startedAt = manualRefreshStartedAtRef.current;
          if (startedAt !== null) {
            const elapsed = Date.now() - startedAt;
            const remaining = REFRESH_SPINNER_MIN_VISIBLE_MS - elapsed;
            if (remaining > 0) {
              await delay(remaining);
            }
          }
          manualRefreshStartedAtRef.current = null;
          setIsManualRefreshPending(false);
        }
      }
    },
    [queryClient, refetchLibraries, refetchSessions, refetchUsers],
  );

  // Reads data freshness without making it a dependency of the polling effect.
  // During playback the realtime sessions channel refetches after every
  // reconciler sync that moves a position, and restarting the interval on each
  // arrival kept it from ever firing.
  const catchUpDashboard = useEffectEvent(() => {
    const resumedPolling = wasDashboardPollingPausedRef.current;
    wasDashboardPollingPausedRef.current = false;
    if (
      resumedPolling &&
      hasDashboardData &&
      (hasStaleDashboardData ||
        !lastDashboardUpdatedAt ||
        Date.now() - lastDashboardUpdatedAt >= DASHBOARD_AUTO_REFRESH_MS)
    ) {
      void refreshDashboard({ manual: true });
      return;
    }

    if (
      lastDashboardUpdatedAt &&
      Date.now() - lastDashboardUpdatedAt >= DASHBOARD_AUTO_REFRESH_MS
    ) {
      void refreshDashboard({ manual: false });
    }
  });

  // Changes once, when the first data timestamp lands, so the catch-up also
  // runs then: returning to the page with cached data older than the cadence
  // refreshes right away.
  const hasLastDashboardUpdate = lastDashboardUpdatedAt !== null;

  useEffect(() => {
    if (!pageActivity.canPollDashboard) {
      wasDashboardPollingPausedRef.current = true;
      return;
    }
    if (isManualRefreshPending) {
      return;
    }
    // A manual refresh started here sets isManualRefreshPending, so this
    // interval is cleared at once and restarts when that refresh settles.
    catchUpDashboard();

    const interval = window.setInterval(() => {
      void refreshDashboard({ manual: false });
    }, DASHBOARD_AUTO_REFRESH_MS);

    return () => {
      window.clearInterval(interval);
    };
  }, [
    hasLastDashboardUpdate,
    isManualRefreshPending,
    pageActivity.canPollDashboard,
    refreshDashboard,
  ]);

  const toggleCustomizing = useCallback(() => {
    layout.setCustomizing(!layout.isCustomizing);
    if (layout.isCustomizing) {
      setIsAddPanelOpen(false);
    }
  }, [layout]);

  return (
    <div className="space-y-6 lg:space-y-8">
      <AdminSectionCommandDialog sections={adminSearchSections} />

      {/* Page header */}
      <PageHeader
        title={t("web.admin.dashboard.page.title")}
        subtitle={t("web.admin.dashboard.page.subtitle")}
        actions={
          <div className="grid w-full gap-2 sm:flex sm:w-auto sm:flex-wrap sm:items-center">
            <div className="grid gap-2 sm:flex sm:items-center">
              {settingsAttention.hiddenCount > 0 && (
                <button
                  type="button"
                  onClick={settingsAttention.restoreAll}
                  disabled={settingsAttention.saving}
                  aria-label={t("web.admin.dashboard.page.showHiddenNoticesLabel", {
                    count: settingsAttention.hiddenCount,
                  })}
                  title={t("web.admin.dashboard.page.showHiddenNoticesHint")}
                  className="border-warning/35 bg-warning/8 text-warning hover:bg-warning/15 focus-visible:ring-ring/60 inline-flex cursor-pointer items-center justify-center gap-1.5 justify-self-start rounded-full border px-2.5 py-1 text-xs font-medium whitespace-nowrap transition-colors focus-visible:ring-[3px] focus-visible:outline-none disabled:pointer-events-none disabled:opacity-50"
                >
                  <TriangleAlert className="h-3.5 w-3.5" aria-hidden="true" />
                  {t("web.admin.dashboard.page.hiddenNoticesChip", {
                    count: settingsAttention.hiddenCount,
                  })}
                </button>
              )}
              {lastUpdatedLabel && (
                <span className="text-muted-foreground text-xs sm:whitespace-nowrap">
                  {lastUpdatedLabel}
                </span>
              )}
              <Button
                variant="outline"
                size="sm"
                className="min-w-[8.25rem] justify-center sm:w-auto"
                onClick={() => {
                  void refreshDashboard({ manual: true, freshInsights: true });
                }}
                disabled={isManualRefreshPending}
                aria-busy={isManualRefreshPending}
              >
                <RefreshCw
                  className={`h-3.5 w-3.5 ${isManualRefreshPending ? "animate-spin" : ""}`}
                />
                {isManualRefreshPending
                  ? t("web.admin.dashboard.page.refreshing")
                  : t("web.admin.dashboard.page.refresh")}
              </Button>
              <Button
                variant="outline"
                size="sm"
                className="cursor-pointer justify-center sm:w-auto"
                onClick={toggleCustomizing}
                aria-pressed={layout.isCustomizing}
              >
                <LayoutDashboard className="h-3.5 w-3.5" />
                {layout.isCustomizing ? t("common.done") : t("web.admin.dashboard.page.customize")}
              </Button>
            </div>
            <Button
              variant="default"
              size="sm"
              className="w-full cursor-pointer sm:w-auto"
              onClick={() => {
                if (libraries.length > 0) {
                  scanAll.mutate();
                }
              }}
              disabled={scanAll.isPending || libraries.length === 0}
            >
              <ScanLine className="h-3.5 w-3.5" />
              {t("web.admin.dashboard.page.scanAllLibraries")}
            </Button>
          </div>
        }
      />

      {/* Setup the server still owes, each item linking to the page that
          fixes it. The admin sidebar marks the broken ones too. Setup the
          admin hides here comes back from the header's "hidden" chip. */}
      <SettingsAttention
        items={settingsAttention.visible}
        onDismiss={settingsAttention.dismiss}
        dismissDisabled={settingsAttention.saving}
      />

      {layout.isCustomizing && (
        <div className="surface-panel-subtle flex flex-wrap items-center gap-x-4 gap-y-2 rounded-xl px-4 py-2.5">
          <Button
            variant="outline"
            size="sm"
            className="cursor-pointer"
            onClick={() => setIsAddPanelOpen(true)}
          >
            <Plus className="h-3.5 w-3.5" />
            {t("web.admin.dashboard.customize.addWidget")}
          </Button>
          <span className="text-muted-foreground text-xs">
            {t("web.admin.dashboard.customize.hint")}
          </span>
          <button
            type="button"
            className="text-muted-foreground hover:text-foreground focus-visible:ring-ring ms-auto cursor-pointer text-xs underline-offset-2 transition-colors hover:underline focus-visible:ring-2 focus-visible:outline-none"
            onClick={() => layout.resetLayout()}
          >
            {t("web.admin.dashboard.customize.resetLayout")}
          </button>
        </div>
      )}

      {layout.serverSaveBlocked && (
        <div role="status" className="text-sm">
          {t("web.admin.dashboard.page.saveBlocked")}
          <Button variant="outline" size="sm" onClick={() => void layout.reloadServerLayout()}>
            {t("web.admin.dashboard.page.reloadServerLayout")}
          </Button>
        </div>
      )}

      <DashboardGrid
        layout={layout}
        isAddPanelOpen={isAddPanelOpen}
        onAddPanelOpenChange={setIsAddPanelOpen}
      />
    </div>
  );
}

// --- Helpers ---

/** The header's "Updated … ago" line. */
function formatRelativeUpdatedLabel(t: Translate, now: number, updatedAt: number) {
  const elapsedMinutes = Math.floor(Math.max(0, now - updatedAt) / 60_000);
  if (elapsedMinutes < 1) {
    return t("web.admin.dashboard.page.updatedJustNow");
  }
  return t("web.admin.dashboard.page.updatedMinutesAgo", {
    minutes: elapsedMinutes,
    minutes_text: elapsedMinutes.toLocaleString(formatLocale()),
  });
}

function delay(ms: number) {
  return new Promise<void>((resolve) => {
    window.setTimeout(resolve, ms);
  });
}
