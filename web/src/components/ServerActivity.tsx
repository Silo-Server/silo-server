import { useState, useMemo, useEffect, useLayoutEffect, useRef } from "react";
import { Link, useLocation } from "react-router";
import { Popover as PopoverPrimitive } from "radix-ui";
import {
  Activity,
  AlertTriangle,
  ChevronRight,
  Clock,
  Loader,
  Pause,
  ScanLine,
} from "lucide-react";
import { SubtitleJobRow } from "@/components/admin/SubtitleJobRow";
import { useAdminSubtitleJobs } from "@/hooks/queries/admin/subtitleJobs";
import { useAdminSessions } from "@/hooks/queries/admin/stats";
import { useTasksIncludingHidden } from "@/hooks/queries/admin/tasks";
import { useActiveScans } from "@/hooks/queries/admin/scans";
import { useAdminLibraries } from "@/hooks/queries/admin/libraries";
import { useAdminDownloadPreparations } from "@/hooks/queries/admin/downloadPreparations";
import type { AdminDownloadPreparation } from "@/api/v2/adminDownloadPreparations";
import {
  useRealtimeEvents,
  type RealtimeConnectionState,
} from "@/components/realtimeEventsContext";
import type { TaskInfo, ScanRun } from "@/api/types";
import {
  activityMethodMeta,
  classifyActivityMethod,
  compareActivityMethods,
} from "@/pages/adminActivityPresentation";
import { cn } from "@/lib/utils";
import { clampTaskProgress, formatTaskProgress } from "@/lib/taskProgress";
import { taskText } from "@/lib/taskText";
import {
  activePreparationCount,
  formatPreparationKind,
  formatRemaining,
  preparationCompactTitle,
  preparationPercent,
  preparationRemainingSeconds,
  preparationRunningLabel,
  preparationWorker,
} from "@/pages/adminDownloadPreparationPresentation";
import { formatLocale } from "@/lib/appLocale";
import {
  numberText,
  useAdminMessages,
  useServerText,
  useT,
  type MessageKey,
  type Translate,
} from "@/i18n";

const CONNECTION_PROBLEM_INDICATOR_DELAY_MS = 4_000;
const MAX_ACTIVITY_SCAN_ROWS = 25;
const MAX_BADGE_COUNT = 99;
const ACTIVE_SCAN_SNAPSHOT_LIMIT = 500;
const MAX_ACTIVITY_PREPARATION_ROWS = 3;
// Joins a scan's mode and its path, which is data.
const DETAIL_SEPARATOR = " · ";
export const PREPARATIONS_HREF = "/admin/downloads?tab=preparation";

export interface ServerActivityProps {
  /** Hide the trigger button entirely when there is no activity */
  hideWhenEmpty?: boolean;
  className?: string;
  /**
   * Show only the count, as a small button on a corner of something else; the
   * collapsed app sidebar puts it on the Admin shield.
   */
  compact?: boolean;
  /** Where the panel opens from the trigger. Defaults to below, end-aligned. */
  side?: "top" | "right" | "bottom" | "left";
  align?: "start" | "center" | "end";
  sideOffset?: number;
  /** Told when the panel opens or closes, e.g. to keep a sidebar expanded. */
  onOpenChange?: (open: boolean) => void;
}

// ── Data hook ────────────────────────────────────────────────
// Channel subscriptions are owned by the parent layout
// (AdminLayoutEventChannels / AdminEventChannels), not here.
function useServerActivityData() {
  const t = useT();
  const subtitleJobs = useAdminSubtitleJobs();
  const { data: sessions = [] } = useAdminSessions();
  const { data: tasks = [] } = useTasksIncludingHidden();
  const { data: scans } = useActiveScans();
  const { data: libraries = [] } = useAdminLibraries();
  // Undefined when the server has no preparation queue (the read answers 503);
  // the section is hidden rather than showing an error.
  const { data: preparations } = useAdminDownloadPreparations();
  const { connectionState } = useRealtimeEvents();

  const activeScans = useMemo(
    () => (scans ?? []).filter((s) => s.status === "accepted" || s.status === "running"),
    [scans],
  );

  const runningTasks = useMemo(() => tasks.filter((t) => t.state === "running"), [tasks]);

  const streamCounts = useMemo(() => {
    const counts: Record<string, number> = {};
    for (const s of sessions) {
      const method = classifyActivityMethod(s);
      counts[method] = (counts[method] || 0) + 1;
    }
    return counts;
  }, [sessions]);

  const runningPreparations = useMemo(
    () => (preparations?.items ?? []).filter((p) => p.state === "running"),
    [preparations],
  );
  const preparationCounts = preparations?.counts;
  // Queued jobs count as activity, as queued scans already do.
  const activePreparations = activePreparationCount(preparationCounts);

  const totalActive =
    sessions.length +
    runningTasks.length +
    activeScans.length +
    activePreparations +
    subtitleJobs.total;

  const libraryName = (id: number) =>
    libraries.find((l) => l.id === id)?.name ??
    t("web.admin.common.serverActivity.libraryFallback", { id: id });

  return {
    sessions,
    runningTasks,
    activeScans,
    streamCounts,
    totalActive,
    libraryName,
    connectionState,
    scansLoaded: scans !== undefined,
    preparationCounts,
    runningPreparations,
    activePreparations,
    subtitleJobs,
  };
}

// ── Main component ───────────────────────────────────────────

function useDelayedConnectionProblem(connectionState: RealtimeConnectionState) {
  const isNonLive = connectionState !== "live";
  const previousIsNonLiveRef = useRef(false);
  const [connectionProblemState, setConnectionProblemState] = useState(false);

  useEffect(() => {
    const wasNonLive = previousIsNonLiveRef.current;
    previousIsNonLiveRef.current = isNonLive;

    if (!isNonLive) {
      setConnectionProblemState(false);
      return;
    }

    if (wasNonLive) {
      return;
    }

    const timeoutID = window.setTimeout(
      () => setConnectionProblemState(true),
      CONNECTION_PROBLEM_INDICATOR_DELAY_MS,
    );
    return () => window.clearTimeout(timeoutID);
  }, [isNonLive]);

  return isNonLive && connectionProblemState;
}

export default function ServerActivity({
  hideWhenEmpty = false,
  onOpenChange,
  ...placement
}: ServerActivityProps) {
  // Mounted on non-admin pages for admins with `hideWhenEmpty`; check activity
  // before requesting the admin locale chunk so an idle Home screen never
  // downloads admin translations.
  const [open, setOpen] = useState(false);
  const { pathname } = useLocation();
  // Browser Back and Forward change the page without closing the panel.
  const [lastPathname, setLastPathname] = useState(pathname);
  if (lastPathname !== pathname) {
    setLastPathname(pathname);
    setOpen(false);
  }
  const data = useServerActivityData();
  const needsDisplay = !hideWhenEmpty || data.totalActive > 0 || open;
  const adminReady = useAdminMessages({ optional: true, enabled: needsDisplay });
  const visible = needsDisplay && adminReady;
  const panelShown = visible && open;
  // Follows what is on screen rather than the clicks, so navigating away or
  // unmounting while open is reported as a close too.
  useLayoutEffect(() => {
    if (!panelShown || !onOpenChange) return;
    onOpenChange(true);
    return () => onOpenChange(false);
  }, [panelShown, onOpenChange]);
  if (!visible) return null;
  return <ServerActivityContent {...placement} data={data} open={open} onOpenChange={setOpen} />;
}

function ServerActivityContent({
  className,
  compact = false,
  side = "bottom",
  align = "end",
  sideOffset = 8,
  data,
  open,
  onOpenChange: setOpen,
}: Omit<ServerActivityProps, "hideWhenEmpty" | "onOpenChange"> & {
  data: ReturnType<typeof useServerActivityData>;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const t = useT();

  const {
    sessions,
    runningTasks,
    activeScans,
    streamCounts,
    totalActive,
    libraryName,
    connectionState,
    scansLoaded,
    preparationCounts,
    runningPreparations,
    activePreparations,
    subtitleJobs,
  } = data;
  const showConnectionProblem = useDelayedConnectionProblem(connectionState);
  const visibleActiveScans = activeScans.slice(0, MAX_ACTIVITY_SCAN_ROWS);
  const hiddenActiveScanCount = activeScans.length - visibleActiveScans.length;
  const activeScansMayBeTruncated = activeScans.length >= ACTIVE_SCAN_SNAPSHOT_LIMIT;
  const totalActiveLabel = formatBadgeCount(totalActive, activeScansMayBeTruncated);

  return (
    <PopoverPrimitive.Root open={open} onOpenChange={setOpen}>
      <PopoverPrimitive.Trigger asChild>
        <button
          type="button"
          aria-label={
            totalActive > 0
              ? t(
                  activeScansMayBeTruncated
                    ? "web.admin.common.serverActivity.trigger.atLeast"
                    : "web.admin.common.serverActivity.trigger.active",
                  {
                    count: totalActive,
                    count_text: totalActive,
                  },
                )
              : t("web.admin.common.serverActivity.trigger.idle")
          }
          className={cn(
            compact
              ? // The ::before widens the 18px count to a 24px target.
                "bg-foreground text-background ring-sidebar focus-visible:outline-ring relative flex h-4.5 min-w-4.5 items-center justify-center rounded-full px-1 text-[0.625rem] font-bold ring-2 before:absolute before:-inset-[3px] focus-visible:outline-2 focus-visible:outline-offset-2"
              : "hover:bg-accent/60 relative flex h-9 w-9 items-center justify-center rounded-xl transition-colors",
            className,
          )}
        >
          {compact ? (
            totalActiveLabel
          ) : (
            <>
              <Activity
                className={`h-[18px] w-[18px] ${
                  totalActive > 0 ? "text-primary" : "text-muted-foreground"
                }`}
              />
              {totalActive > 0 && (
                <span className="bg-foreground text-background ring-background absolute -end-0.5 -top-0.5 flex h-4.5 min-w-4.5 items-center justify-center rounded-full px-1 text-[0.625rem] font-bold ring-2">
                  {totalActiveLabel}
                </span>
              )}
            </>
          )}
          {showConnectionProblem && (
            <span
              className={cn(
                "absolute rounded-full bg-red-500",
                compact
                  ? "ring-sidebar -start-1 -bottom-1 h-2 w-2 ring-1"
                  : "ring-background -end-0.5 -bottom-0.5 h-2.5 w-2.5 ring-2",
              )}
              aria-hidden="true"
            />
          )}
        </button>
      </PopoverPrimitive.Trigger>

      <PopoverPrimitive.Portal>
        <PopoverPrimitive.Content
          side={side}
          align={align}
          sideOffset={sideOffset}
          collisionPadding={12}
          className="data-[state=closed]:animate-out data-[state=closed]:fade-out-0 data-[state=closed]:zoom-out-95 data-[state=open]:animate-in data-[state=open]:fade-in-0 data-[state=open]:zoom-in-95 z-50 flex max-h-(--radix-popover-content-available-height) w-[320px] max-w-[calc(100vw-1.5rem)] origin-[var(--radix-popover-content-transform-origin)] flex-col rounded-2xl border border-[color-mix(in_srgb,var(--border)_72%,transparent)] bg-[color-mix(in_srgb,var(--surface)_95%,transparent)] p-0 shadow-[0_24px_50px_-12px_rgb(0_0_0/0.5)] backdrop-blur-2xl"
        >
          {/* Header */}
          <div className="flex items-center justify-between border-b border-[color-mix(in_srgb,var(--border)_50%,transparent)] px-4 py-3">
            <span className="text-[0.8125rem] font-bold">
              {t("web.admin.common.serverActivity.title")}
            </span>
            {connectionState !== "live" && (
              <span className="text-warning text-[0.625rem] font-medium">
                {connectionState === "connecting"
                  ? t("web.admin.common.serverActivity.connecting")
                  : t("web.admin.common.serverActivity.disconnected")}
              </span>
            )}
          </div>

          <div className="max-h-[400px] min-h-0 overflow-y-auto">
            {/* Recent preparation failures are not activity, but hiding them
                behind the empty state would leave them nowhere to be seen. */}
            {totalActive === 0 && scansLoaded && !preparationCounts?.failed_recent ? (
              <div className="text-muted-foreground px-4 py-8 text-center text-sm">
                {t("web.admin.common.serverActivity.empty")}
              </div>
            ) : (
              <>
                {subtitleJobs.total > 0 && (
                  <ActivitySection
                    title={t("web.admin.subtitleJobs.title")}
                    count={subtitleJobs.total}
                    href="/admin/insights?view=subtitle-jobs"
                    onNavigate={() => setOpen(false)}
                  >
                    {subtitleJobs.jobs.slice(0, 3).map((job) => (
                      <SubtitleJobRow key={job.id} job={job} compact />
                    ))}
                  </ActivitySection>
                )}
                {/* Streams */}
                <ActivitySection
                  title={t("web.admin.common.serverActivity.streams")}
                  count={sessions.length}
                  href="/admin/insights"
                  onNavigate={() => setOpen(false)}
                >
                  {sessions.length > 0 ? (
                    <div className="space-y-1.5">
                      {Object.entries(streamCounts)
                        .sort(([a], [b]) => compareActivityMethods(a, b))
                        .map(([method, count]) => (
                          <StreamCountRow key={method} method={method} count={count} />
                        ))}
                    </div>
                  ) : (
                    <EmptyRow>{t("web.admin.common.serverActivity.noStreams")}</EmptyRow>
                  )}
                </ActivitySection>

                {/* Tasks */}
                <ActivitySection
                  title={t("web.admin.common.serverActivity.tasks")}
                  count={runningTasks.length}
                  href="/admin/tasks"
                  onNavigate={() => setOpen(false)}
                >
                  {runningTasks.length > 0 ? (
                    <div className="space-y-2">
                      {runningTasks.map((task) => (
                        <TaskRow key={task.key} task={task} onNavigate={() => setOpen(false)} />
                      ))}
                    </div>
                  ) : (
                    <EmptyRow>{t("web.admin.common.serverActivity.noTasks")}</EmptyRow>
                  )}
                </ActivitySection>

                {/* Scans */}
                <ActivitySection
                  title={t("web.admin.common.serverActivity.scans")}
                  count={activeScans.length}
                  countIsLowerBound={activeScansMayBeTruncated}
                  href="/admin/libraries"
                  onNavigate={() => setOpen(false)}
                  last={!preparationCounts}
                >
                  {activeScans.length > 0 ? (
                    <div className="space-y-1.5">
                      {visibleActiveScans.map((scan) => (
                        <ScanRow
                          key={scan.id}
                          scan={scan}
                          libraryName={libraryName(scan.library_id)}
                        />
                      ))}
                      {hiddenActiveScanCount > 0 && (
                        <MoreRows
                          count={hiddenActiveScanCount}
                          countIsLowerBound={activeScansMayBeTruncated}
                        />
                      )}
                    </div>
                  ) : (
                    <EmptyRow>{t("web.admin.common.serverActivity.noScans")}</EmptyRow>
                  )}
                </ActivitySection>

                {preparationCounts && (
                  <ActivitySection
                    title={t("web.admin.common.serverActivity.preparing")}
                    count={activePreparations}
                    href={PREPARATIONS_HREF}
                    onNavigate={() => setOpen(false)}
                    last
                  >
                    <PreparationsSummary
                      running={runningPreparations}
                      queued={preparationCounts.queued}
                      retrying={preparationCounts.retrying}
                      paused={preparationCounts.paused}
                      failed={preparationCounts.failed_recent}
                      onNavigate={() => setOpen(false)}
                    />
                  </ActivitySection>
                )}
              </>
            )}
          </div>
        </PopoverPrimitive.Content>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  );
}

// ── Sub-components ───────────────────────────────────────────

function ActivitySection({
  title,
  count,
  countIsLowerBound = false,
  href,
  onNavigate,
  last = false,
  children,
}: {
  title: string;
  count: number;
  countIsLowerBound?: boolean;
  href: string;
  onNavigate: () => void;
  last?: boolean;
  children: React.ReactNode;
}) {
  const t = useT();
  return (
    <div
      className={
        last
          ? "px-4 py-3"
          : "border-b border-[color-mix(in_srgb,var(--border)_40%,transparent)] px-4 py-3"
      }
    >
      <div className="mb-2 flex items-center justify-between">
        <div className="flex items-center gap-2">
          <span className="text-muted-foreground text-[0.625rem] font-semibold tracking-[0.12em] uppercase">
            {title}
          </span>
          {count > 0 && (
            <span className="bg-primary/10 text-primary rounded-md px-1.5 py-0.5 text-[0.625rem] leading-none font-bold">
              {formatBadgeCount(count, countIsLowerBound)}
            </span>
          )}
        </div>
        <Link
          to={href}
          onClick={onNavigate}
          className="text-muted-foreground hover:text-primary flex items-center gap-0.5 text-[0.625rem] font-medium transition-colors"
        >
          {t("web.admin.common.serverActivity.viewAll")}
          <ChevronRight className="h-3 w-3" />
        </Link>
      </div>
      {children}
    </div>
  );
}

function formatBadgeCount(count: number, countIsLowerBound = false) {
  if (countIsLowerBound) {
    return numberText(count > MAX_BADGE_COUNT ? `${MAX_BADGE_COUNT}+` : `${count}+`);
  }
  return numberText(count > MAX_BADGE_COUNT ? `${MAX_BADGE_COUNT}+` : count);
}

function StreamCountRow({ method, count }: { method: string; count: number }) {
  const t = useT();
  const meta = activityMethodMeta(method);
  return (
    <div className="flex items-center gap-2.5">
      <span className={`h-2 w-2 rounded-full ${meta.swatchClass}`} />
      <span className="text-[0.75rem] font-medium">
        {t("web.admin.common.serverActivity.streamCount", {
          count,
          count_text: count,
          method: meta.label,
        })}
      </span>
    </div>
  );
}

function TaskRow({ task, onNavigate }: { task: TaskInfo; onNavigate: () => void }) {
  const t = useT();
  const serverText = useServerText();
  const hasDeterminateProgress = task.progress > 0;

  return (
    <div className="space-y-1">
      <div className="flex items-center justify-between">
        {/* Hidden workers are absent from the task list, so link each row to its own page. */}
        <Link
          to={`/admin/tasks/${task.key}`}
          onClick={onNavigate}
          className="hover:text-primary truncate text-[0.75rem] font-medium transition-colors hover:underline"
        >
          {taskText(serverText, task, "name")}
        </Link>
        {hasDeterminateProgress ? (
          <span className="text-muted-foreground ms-2 shrink-0 text-[0.625rem] font-semibold tabular-nums">
            {formatTaskProgress(task.progress)}
          </span>
        ) : (
          <span className="text-primary ms-2 flex shrink-0 items-center gap-1 text-[0.625rem] font-semibold">
            <Loader className="h-3 w-3 animate-spin" aria-hidden="true" />
            {t("web.admin.common.serverActivity.running")}
          </span>
        )}
      </div>
      {hasDeterminateProgress && (
        <div className="bg-muted h-1.5 overflow-hidden rounded-full">
          <div
            className="bg-primary h-full rounded-full transition-[width] duration-300 ease-out"
            style={{ width: `${clampTaskProgress(task.progress)}%` }}
          />
        </div>
      )}
    </div>
  );
}

function PreparationsSummary({
  running,
  queued,
  retrying,
  paused,
  failed,
  onNavigate,
}: {
  running: AdminDownloadPreparation[];
  queued: number;
  retrying: number;
  paused: number;
  failed: number;
  onNavigate: () => void;
}) {
  const t = useT();
  const visible = running.slice(0, MAX_ACTIVITY_PREPARATION_ROWS);
  // Running jobs past the visible rows join the waiting line, so the counts
  // still add up to the section badge.
  const hiddenRunning = running.length - visible.length;
  const waiting = [
    hiddenRunning > 0
      ? t("web.admin.common.serverActivity.moreRunning", {
          count: hiddenRunning,
          count_text: hiddenRunning,
        })
      : "",
    queued > 0 ? t("web.admin.common.serverActivity.queued", localeCount(queued)) : "",
    retrying > 0 ? t("web.admin.common.serverActivity.retrying", localeCount(retrying)) : "",
  ].filter(Boolean);

  if (visible.length === 0 && waiting.length === 0 && paused === 0 && failed === 0) {
    return <EmptyRow>{t("web.admin.common.serverActivity.noPreparations")}</EmptyRow>;
  }
  return (
    <div className="space-y-2.5">
      {visible.map((prep) => (
        <PreparationRow key={prep.id} prep={prep} onNavigate={onNavigate} />
      ))}
      {waiting.length > 0 && (
        <div
          className={cn(
            "text-muted-foreground flex items-center gap-1.5 text-[0.6875rem]",
            visible.length > 0 &&
              "border-t border-[color-mix(in_srgb,var(--border)_35%,transparent)] pt-1.5",
          )}
        >
          <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
          {waiting.join(" · ")}
        </div>
      )}
      {paused > 0 && (
        <div className="text-muted-foreground flex items-center gap-1.5 text-[0.6875rem]">
          <Pause className="h-3 w-3 shrink-0" aria-hidden="true" />
          {t("web.admin.common.serverActivity.paused", localeCount(paused))}
        </div>
      )}
      {failed > 0 && (
        <div className="text-destructive flex items-center gap-1.5 text-[0.6875rem] font-medium">
          <AlertTriangle className="h-3 w-3 shrink-0" aria-hidden="true" />
          {t("web.admin.common.serverActivity.failedRecent", localeCount(failed))}
        </div>
      )}
    </div>
  );
}

function PreparationRow({
  prep,
  onNavigate,
}: {
  prep: AdminDownloadPreparation;
  onNavigate: () => void;
}) {
  const t = useT();
  const percent = preparationPercent(prep);
  const worker = preparationWorker(prep);
  const detail = [
    formatPreparationKind(prep),
    worker?.name,
    formatRemaining(preparationRemainingSeconds(prep)),
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <div className="space-y-1">
      <div className="flex items-center justify-between">
        <Link
          to={PREPARATIONS_HREF}
          onClick={onNavigate}
          className="hover:text-primary truncate text-[0.75rem] font-medium transition-colors hover:underline"
        >
          {preparationCompactTitle(prep)}
        </Link>
        {percent != null ? (
          <span className="text-muted-foreground ms-2 shrink-0 text-[0.625rem] font-semibold tabular-nums">
            {t("web.admin.common.serverActivity.percent", { percent: Math.floor(percent) })}
          </span>
        ) : (
          <span className="text-primary ms-2 flex shrink-0 items-center gap-1 text-[0.625rem] font-semibold">
            <Loader className="h-3 w-3 animate-spin" aria-hidden="true" />
            {preparationRunningLabel(prep)}
          </span>
        )}
      </div>
      {percent != null && (
        <div
          className="bg-muted h-1.5 overflow-hidden rounded-full"
          role="progressbar"
          aria-label={t("web.admin.common.serverActivity.progressLabel", {
            title: preparationCompactTitle(prep),
          })}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={Math.floor(percent)}
        >
          <div
            className="bg-primary h-full rounded-full transition-[width] duration-300 ease-out"
            style={{ width: `${percent}%` }}
          />
        </div>
      )}
      <div className="text-muted-foreground truncate text-[0.625rem]">{detail}</div>
    </div>
  );
}

function ScanRow({ scan, libraryName }: { scan: ScanRun; libraryName: string }) {
  const t = useT();
  const progressLabel = formatScanProgress(scan, t);
  return (
    <div className="flex items-start gap-2.5">
      {scan.status === "running" ? (
        <Loader className="text-primary mt-0.5 h-3.5 w-3.5 animate-spin" />
      ) : (
        <ScanLine className="text-muted-foreground mt-0.5 h-3.5 w-3.5" />
      )}
      <div className="min-w-0 flex-1 space-y-0.5">
        <div className="flex items-center gap-2">
          <span dir="auto" className="truncate text-[0.75rem] font-medium">
            {libraryName}
          </span>
          <span className="text-muted-foreground ms-auto shrink-0 text-[0.625rem]">
            {scan.status === "running"
              ? t("web.admin.common.serverActivity.scanning")
              : t("web.admin.common.serverActivity.scanQueued")}
          </span>
        </div>
        <div className="text-muted-foreground truncate text-[0.625rem]">
          {formatScanLabel(scan, t)}
          {scan.path ? DETAIL_SEPARATOR + scan.path : null}
        </div>
        {progressLabel && (
          <div className="text-muted-foreground/80 truncate text-[0.625rem]">{progressLabel}</div>
        )}
      </div>
    </div>
  );
}

const SCAN_MODE_LABELS: Record<string, MessageKey> = {
  library: "web.admin.common.serverActivity.scanMode.library",
  subtree: "web.admin.common.serverActivity.scanMode.subtree",
  file: "web.admin.common.serverActivity.scanMode.file",
};

function formatScanLabel(scan: ScanRun, t: Translate) {
  const key = SCAN_MODE_LABELS[scan.mode];
  return key ? t(key) : scan.mode;
}

function formatScanProgress(scan: ScanRun, t: Translate) {
  const result = scan.result;
  if (!result) {
    return null;
  }
  if (result.total_files && result.files_processed) {
    const percent = Math.max(
      0,
      Math.min(100, Math.round((result.files_processed / result.total_files) * 100)),
    );
    return t("web.admin.common.serverActivity.scanProgress", {
      message: result.message ?? t("web.admin.common.serverActivity.processingFiles"),
      processed: result.files_processed.toLocaleString(formatLocale()),
      total: result.total_files.toLocaleString(formatLocale()),
      percent: percent,
    });
  }
  if (result.message) {
    return result.message;
  }
  return null;
}

function EmptyRow({ children }: { children: React.ReactNode }) {
  return <div className="text-muted-foreground py-1 text-[0.6875rem]">{children}</div>;
}

function MoreRows({
  count,
  countIsLowerBound = false,
}: {
  count: number;
  countIsLowerBound?: boolean;
}) {
  const t = useT();
  return (
    <div className="text-muted-foreground border-t border-[color-mix(in_srgb,var(--border)_35%,transparent)] pt-1.5 text-[0.6875rem]">
      {t(
        countIsLowerBound
          ? "web.admin.common.serverActivity.moreScansAtLeast"
          : "web.admin.common.serverActivity.moreScans",
        localeCount(count),
      )}
    </div>
  );
}

/** Plural values for a count printed in the interface locale's digits. */
function localeCount(count: number) {
  return { count, count_text: count.toLocaleString(formatLocale()) };
}
