import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import { Info, X } from "lucide-react";

import { Card, CardContent, CardHeader } from "@/components/ui/card";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import {
  useAdminInsightsProblems,
  type AdminInsightsProblems,
  type AdminInsightsProblemsQuery,
} from "@/hooks/queries/admin/insights";
import { useAdminPlaybackHistoryEntry } from "@/hooks/queries/admin/history";
import { motionScrollBehavior } from "@/hooks/usePrefersReducedMotion";
import { exactAmount, useT, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import type { MessageKey } from "@/locales/keys";

import { SessionDetailSheet } from "../admin-history/SessionDetailSheet";
import { activityMethodMeta } from "../adminActivityPresentation";
import { ADAPTATION_REASON_CODES, getAdaptationReasonByCode } from "../adminActivityReasons";
import {
  buildInsightsWindowQueryParams,
  formatShortCalendarDate,
  insightRefreshProps,
  type InsightsFilterState,
} from "./insightsHelpers";
import { InsightKpiCard, InsightSectionError } from "./insightsShared";
import { RecentProblems, RefusedStarts, TruncationNote } from "./ProblemsLists";
import { ProblemDistribution } from "./ProblemDistribution";
import { PROBLEM_KINDS, REFUSAL_KINDS } from "./problemTimeline";
import type { useProblemPreferences } from "./useProblemPreferences";
import { useProblemPage } from "./useProblemPage";
import { ProblemPagination } from "./problemPagination";
import { displayName, formatCount, refusalReasonLabel } from "./problemsFormat";

const ALL_VALUE = "all";

const GROUP_BY_VALUES = [
  "client",
  "platform",
  "device",
  "play_method",
  "adaptation_reason",
] as const;
type GroupBy = (typeof GROUP_BY_VALUES)[number];

const GROUP_BY_LABELS: Record<GroupBy, MessageKey> = {
  client: "web.admin.insights.problems.groupBy.client",
  platform: "web.admin.devices.groupBy.platform",
  device: "web.admin.insights.problems.groupBy.device",
  play_method: "web.admin.insights.problems.groupBy.playMethod",
  adaptation_reason: "web.admin.insights.problems.groupBy.adaptationReason",
};

const PLAY_METHODS = ["direct", "remux", "transcode"] as const;
type PlayMethod = (typeof PLAY_METHODS)[number];

const NO_PROBLEMS: AdminInsightsProblems["problems"] = [];

/** What the URL asks of this tab, beyond the page's shared window. */
interface ProblemsView {
  groupBy: GroupBy;
  clientName: string | undefined;
  devicePlatform: string | undefined;
  deviceModel: string | undefined;
  playMethod: PlayMethod | undefined;
  adaptationReason: string | undefined;
  problemKind: keyof typeof PROBLEM_KINDS | "problems" | undefined;
  refusalKind: keyof typeof REFUSAL_KINDS | undefined;
}

/**
 * The URL filter a group row of this grouping sets, or null when its key names
 * nothing the filter accepts: the "unknown" and "none" rows of a method or
 * reason group.
 */
function groupFilter(groupBy: GroupBy, key: string): { param: string; value: string } | null {
  switch (groupBy) {
    case "client":
      return { param: "client_name", value: key };
    case "platform":
      return { param: "device_platform", value: key };
    case "device":
      return { param: "device_model", value: key };
    case "play_method": {
      const value = PLAY_METHODS.find((method) => method === key);
      return value ? { param: "play_method", value } : null;
    }
    case "adaptation_reason": {
      const value = ADAPTATION_REASON_CODES.find((code) => code === key);
      return value ? { param: "adaptation_reason", value } : null;
    }
  }
}

function groupLabel(t: Translate, groupBy: GroupBy, key: string): string {
  switch (groupBy) {
    case "play_method":
      return key === "unknown"
        ? t("web.admin.insights.problems.group.unknown")
        : activityMethodMeta(key).label;
    case "adaptation_reason":
      if (key === "none") return t("web.admin.insights.problems.group.noConversion");
      if (key === "unknown") return t("web.admin.insights.problems.group.unknown");
      return getAdaptationReasonByCode(key)?.label ?? key;
    default:
      return displayName(t, key);
  }
}

function parseProblemsView(params: URLSearchParams): ProblemsView {
  const text = (name: string) => params.get(name)?.trim() || undefined;
  const problemKind = (Object.keys(PROBLEM_KINDS) as (keyof typeof PROBLEM_KINDS)[]).find(
    (kind) => kind === params.get("problem_kind"),
  );
  const refusalKind = (Object.keys(REFUSAL_KINDS) as (keyof typeof REFUSAL_KINDS)[]).find(
    (kind) => kind === params.get("refusal_kind"),
  );
  return {
    problemKind: params.get("problem_kind") === "problems" ? "problems" : problemKind,
    refusalKind,
    groupBy: GROUP_BY_VALUES.find((value) => value === params.get("group_by")) ?? "client",
    clientName: text("client_name"),
    devicePlatform: text("device_platform"),
    deviceModel: text("device_model"),
    playMethod: PLAY_METHODS.find((value) => value === params.get("play_method")),
    adaptationReason: ADAPTATION_REASON_CODES.find(
      (value) => value === params.get("adaptation_reason"),
    ),
  };
}

export function ProblemsTab({
  preferences,
  filters,
  refresh,
}: {
  preferences: ReturnType<typeof useProblemPreferences>;
  filters: InsightsFilterState;
  refresh: number;
}) {
  const t = useT();

  const { params: searchParams, updateParams, sizes, setSize } = preferences;
  const view = useMemo(() => parseProblemsView(searchParams), [searchParams]);
  const detailTrigger = useRef<HTMLButtonElement | null>(null);
  const [openSessionId, setOpenSessionId] = useState<string | null>(null);

  const scope = useMemo<AdminInsightsProblemsQuery>(
    () => ({
      ...buildInsightsWindowQueryParams(filters),
      group_by: view.groupBy,
      ...(view.clientName ? { client_name: view.clientName } : {}),
      ...(view.devicePlatform ? { device_platform: view.devicePlatform } : {}),
      ...(view.deviceModel ? { device_model: view.deviceModel } : {}),
      ...(view.playMethod ? { play_method: view.playMethod } : {}),
      ...(view.adaptationReason ? { adaptation_reason: view.adaptationReason } : {}),
    }),
    [filters, view],
  );
  const { problemKind, refusalKind } = view;
  const groupsPage = useProblemPage([refresh, scope], sizes.groups, (size) =>
    setSize("groups", size),
  );
  const problemsPage = useProblemPage([refresh, scope, problemKind], sizes.problems, (size) =>
    setSize("problems", size),
  );
  const refusalsPage = useProblemPage([refresh, scope, refusalKind], sizes.refusals, (size) =>
    setSize("refusals", size),
  );
  const { capability, query } = useAdminInsightsProblems(scope, {
    // All three lists share the response window until they are back on page one.
    as_of: groupsPage.asOf ?? problemsPage.asOf ?? refusalsPage.asOf,
    groups_offset: groupsPage.offset,
    groups_limit: groupsPage.pageSize,
    problems_offset: problemsPage.offset,
    problems_limit: problemsPage.pageSize,
    refusals_offset: refusalsPage.offset,
    refusals_limit: refusalsPage.pageSize,
    problem_kind: problemKind,
    refusal_kind: refusalKind,
  });
  const data = query.data;
  const showTimeline = capability.data === "paged" && !!data && "timeline" in data;
  // The router can commit the new filter after the click's local state updates.
  // Wait for that filter and its rows before measuring the destination.
  const pendingJump = useRef<ProblemsView["problemKind"] | ProblemsView["refusalKind"]>(undefined);
  useEffect(() => {
    const kind = pendingJump.current;
    if (!kind || query.isPlaceholderData || query.isFetching) return;
    if (kind !== problemKind && kind !== refusalKind) return;
    pendingJump.current = undefined;
    if (!showTimeline || query.error) return;
    const heading = document.getElementById(
      kind === problemKind ? "recent-problems" : "refused-starts",
    );
    heading?.focus({ preventScroll: true });
    heading?.scrollIntoView?.({ behavior: motionScrollBehavior(), block: "start" });
  });

  const problems = data?.problems ?? NO_PROBLEMS;

  const detailQuery = useAdminPlaybackHistoryEntry(openSessionId);
  const openIndex = openSessionId
    ? problems.findIndex((problem) => problem.session_id === openSessionId)
    : -1;

  const setParam = useCallback(
    (name: string, value: string | null) => {
      updateParams((next) => {
        if (value) {
          next.set(name, value);
        } else {
          next.delete(name);
        }
      });
    },
    [updateParams],
  );

  const chips = [
    view.clientName && {
      param: "client_name",
      label: t("web.admin.history.filter.activeChip.client", {
        value: displayName(t, view.clientName),
      }),
    },
    view.devicePlatform && {
      param: "device_platform",
      label: t("web.admin.history.filter.activeChip.platform", {
        value: displayName(t, view.devicePlatform),
      }),
    },
    view.deviceModel && {
      param: "device_model",
      label: t("web.admin.insights.problems.chip.device", {
        value: displayName(t, view.deviceModel),
      }),
    },
  ].filter((chip): chip is { param: string; label: string } => Boolean(chip));

  if (capability.isPending || query.isLoading) {
    return (
      <div className="space-y-5">
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-5">
          {Array.from({ length: 5 }).map((_, i) => (
            <Skeleton key={i} className="h-28 rounded-2xl" />
          ))}
        </div>
        <Skeleton className="h-64 rounded-2xl" />
        <Skeleton className="h-64 rounded-2xl" />
      </div>
    );
  }

  if (capability.data === "denied" || capability.data === "unavailable") {
    return (
      <InsightSectionError
        error={
          new Error(
            t(
              capability.data === "denied"
                ? "error.permission_denied"
                : "error.dependency_unavailable",
            ),
          )
        }
        onRetry={() => void capability.refetch()}
      />
    );
  }

  if (capability.error || query.error || !data) {
    return (
      <InsightSectionError
        error={capability.error ?? query.error}
        onRetry={() => {
          void (capability.error ? capability : query).refetch();
        }}
      />
    );
  }

  const { coverage, totals } = data;
  function showProblems(kind: NonNullable<ProblemsView["problemKind"]>) {
    pendingJump.current = kind;
    if (kind === problemKind) problemsPage.onPageChange(0);
    setParam("problem_kind", kind);
  }
  function showRefusals(kind: keyof typeof REFUSAL_KINDS) {
    pendingJump.current = kind;
    if (kind === refusalKind) refusalsPage.onPageChange(0);
    setParam("refusal_kind", kind);
  }
  const pagination = (
    table: "groups" | "problems" | "refusals",
    page: ReturnType<typeof useProblemPage>,
  ) => {
    if (capability.data === "paged" && "groups_total" in data) {
      return (
        <ProblemPagination
          pagination={page}
          total={data[`${table}_total`]}
          asOf={data.as_of}
          updating={query.isFetching || query.isPlaceholderData}
        />
      );
    }
    return data[`${table}_truncated`] ? (
      <TruncationNote kind={table === "groups" ? "groups" : "newest"} limit={data[table].length} />
    ) : null;
  };
  const refused = totals.refused_starts;
  const sessionProblems = totals.failed_starts + totals.heavy_buffering;
  function summaryAction(kind: NonNullable<ProblemsView["problemKind"]>, count: number) {
    if (!showTimeline) return undefined;
    if (count) return () => showProblems(kind);
    // The two start totals include refusals even if there were no playback sessions.
    if ((kind === "failed_start" || kind === "problems") && refused.fault)
      return () => showRefusals("fault");
  }
  function refusalLink(kind: keyof typeof REFUSAL_KINDS, label: string) {
    if (!showTimeline || !refused[kind]) return label;
    return (
      <button
        type="button"
        className="hover:text-foreground focus-visible:ring-ring relative cursor-pointer rounded-sm text-start underline decoration-dotted underline-offset-2 focus-visible:ring-2 focus-visible:outline-none"
        onClick={() => showRefusals(kind)}
      >
        {label}
      </button>
    );
  }
  const unreported = coverage.unreported_sessions;
  const emptyText =
    coverage.sessions === 0
      ? t("web.admin.insights.problems.empty.noSessions")
      : coverage.reporting_sessions === 0
        ? t("web.admin.insights.problems.empty.noReports")
        : t("web.admin.insights.problems.empty.noProblems");
  const refusalsReachBack = Date.parse(data.from) < Date.parse(coverage.refusals_since);

  return (
    <TooltipProvider delayDuration={150}>
      <div {...insightRefreshProps(query.isPlaceholderData, "space-y-5")}>
        {!showTimeline && (problemKind || refusalKind) && (
          <p role="status" className="text-muted-foreground text-sm">
            <strong>{t("web.catalog.filters.heading")}</strong> {t("error.capability_unsupported")}
          </p>
        )}
        <div className="flex flex-wrap items-center gap-2">
          <Select
            value={view.playMethod ?? ALL_VALUE}
            onValueChange={(value) => setParam("play_method", value === ALL_VALUE ? null : value)}
          >
            <SelectTrigger
              aria-label={t("web.admin.insights.problems.groupBy.playMethod")}
              className="h-8 max-w-[14rem] min-w-[8.5rem] text-xs"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_VALUE}>{t("web.admin.history.filter.allMethods")}</SelectItem>
              {PLAY_METHODS.map((method) => (
                <SelectItem key={method} value={method}>
                  {activityMethodMeta(method).label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select
            value={view.adaptationReason ?? ALL_VALUE}
            onValueChange={(value) =>
              setParam("adaptation_reason", value === ALL_VALUE ? null : value)
            }
          >
            <SelectTrigger
              aria-label={t("web.admin.insights.problems.groupBy.adaptationReason")}
              className="h-8 max-w-[14rem] min-w-[8.5rem] text-xs"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_VALUE}>
                {t("web.admin.insights.problems.filter.allReasons")}
              </SelectItem>
              {ADAPTATION_REASON_CODES.map((code) => (
                <SelectItem key={code} value={code}>
                  {getAdaptationReasonByCode(code)?.label ?? code}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {chips.map((chip) => (
            <span
              key={chip.param}
              className="border-border bg-muted/40 inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-xs"
            >
              <span className="bidi-text" dir="auto">
                {chip.label}
              </span>
              <button
                type="button"
                onClick={() => setParam(chip.param, null)}
                aria-label={t("web.admin.history.filter.removeChip", { label: chip.label })}
                className="text-muted-foreground hover:text-foreground focus-visible:ring-ring cursor-pointer rounded-sm focus-visible:ring-2 focus-visible:outline-none"
              >
                <X className="h-3 w-3" />
              </button>
            </span>
          ))}
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-5">
          <InsightKpiCard
            label={t("web.admin.insights.problems.card.problems")}
            value={formatCount(totals.problems)}
            onClick={summaryAction("problems", sessionProblems)}
            accent={totals.problems > 0 ? "warning" : "default"}
            subtext={
              <>
                <div>
                  {t("web.admin.insights.problems.card.inSessions", {
                    amount: exactAmount(coverage.sessions),
                    count: formatCount(sessionProblems),
                    sessions: formatCount(coverage.sessions),
                  })}
                </div>
                <div>
                  {refusalLink(
                    "fault",
                    t("web.admin.insights.problems.card.refusedStarts", {
                      amount: exactAmount(refused.fault),
                      count: formatCount(refused.fault),
                    }),
                  )}
                </div>
              </>
            }
          />
          <InsightKpiCard
            label={t("web.admin.insights.problems.card.failedStarts")}
            value={formatCount(totals.failed_starts + refused.fault)}
            onClick={summaryAction("failed_start", totals.failed_starts)}
            subtext={
              <>
                <div>
                  {t("web.admin.insights.problems.card.inSessionsOnly", {
                    count: formatCount(totals.failed_starts),
                  })}
                </div>
                <div>
                  {refusalLink(
                    "fault",
                    t("web.admin.insights.problems.card.refusedByServer", {
                      count: formatCount(refused.fault),
                    }),
                  )}
                </div>
              </>
            }
          />
          <InsightKpiCard
            label={t("web.admin.insights.problems.kind.heavyBuffering")}
            value={formatCount(totals.heavy_buffering)}
            onClick={summaryAction("heavy_buffering", totals.heavy_buffering)}
            subtext={
              coverage.unverified_web_sessions > 0 ? (
                <span className="inline-flex flex-wrap items-center gap-1">
                  {t("web.admin.insights.problems.card.webUnverified", {
                    amount: exactAmount(coverage.unverified_web_sessions),
                    count: formatCount(coverage.unverified_web_sessions),
                  })}
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <button
                        type="button"
                        aria-label={t("web.admin.insights.problems.unverifiedTooltip")}
                        className="text-muted-foreground hover:text-foreground focus-visible:ring-ring relative cursor-pointer rounded-sm focus-visible:ring-2 focus-visible:outline-none"
                      >
                        <Info className="h-3.5 w-3.5" />
                      </button>
                    </TooltipTrigger>
                    <TooltipContent>
                      {t("web.admin.insights.problems.unverifiedTooltip")}
                    </TooltipContent>
                  </Tooltip>
                </span>
              ) : undefined
            }
          />
          <InsightKpiCard
            label={t("web.admin.insights.problems.kind.endedBeforePicture")}
            value={formatCount(totals.ended_before_picture)}
            onClick={summaryAction("ended_before_picture", totals.ended_before_picture)}
            subtext={t("web.admin.insights.problems.card.notCounted")}
          />
          {/* A grid item's own box stretches to the row, so the card inside must fill it. */}
          <div className="flex *:flex-1 sm:col-span-2 xl:col-span-1">
            <InsightKpiCard
              label={t("web.admin.insights.problems.kind.notSupported")}
              value={formatCount(refused.not_supported)}
              onClick={
                showTimeline && refused.not_supported
                  ? () => showRefusals("not_supported")
                  : undefined
              }
              subtext={<NotSupportedReasons reasons={data.not_supported_reasons} />}
            />
          </div>
        </div>

        <div className="text-muted-foreground space-y-1 text-xs">
          {coverage.sessions > 0 && coverage.reports_since ? (
            <p>
              {t("web.admin.insights.problems.coverage", {
                sessions_amount: exactAmount(coverage.sessions),
                pictured: formatCount(coverage.pictured_sessions),
                sessions: formatCount(coverage.sessions),
                unreported_amount: exactAmount(unreported),
                unreported: formatCount(unreported),
                date: formatShortCalendarDate(coverage.reports_since),
              })}
            </p>
          ) : null}
          {refused.policy > 0 ? (
            <p>
              {refusalLink(
                "policy",
                t("web.admin.insights.problems.policyRefusals", {
                  policy: formatCount(refused.policy),
                }),
              )}
            </p>
          ) : null}
          {refusalsReachBack ? <p>{t("web.admin.insights.problems.refusalRetention")}</p> : null}
        </div>

        <Card className="surface-panel rounded-2xl border-0">
          <CardHeader className="flex flex-row flex-wrap items-center space-y-0 gap-x-3 gap-y-2">
            <span className="text-muted-foreground text-xs font-medium">
              {t("web.admin.insights.problems.groupBy.label")}
            </span>
            <Select
              value={view.groupBy}
              onValueChange={(value) => setParam("group_by", value === "client" ? null : value)}
            >
              <SelectTrigger
                aria-label={t("web.admin.insights.problems.groupBy.label")}
                className="h-8 min-w-[8.5rem] text-xs"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {GROUP_BY_VALUES.map((value) => (
                  <SelectItem key={value} value={value}>
                    {t(GROUP_BY_LABELS[value])}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <span className="text-muted-foreground text-xs">
              {t("web.admin.insights.problems.groupBy.hint")}
            </span>
          </CardHeader>
          <CardContent>
            {data.groups.length === 0 ? (
              <div className="text-muted-foreground py-10 text-center text-sm">{emptyText}</div>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t(GROUP_BY_LABELS[data.group_by])}</TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.devices.versions.sessionsColumn")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.problems.column.withPicture")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.problems.card.failedStarts")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.problems.kind.endedBeforePicture")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.problems.kind.heavyBuffering")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.problems.refusedStarts")}
                    </TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {data.groups.map((group) => {
                    // The rows follow the grouping the data was read with, which
                    // lags the selector while a new read is in flight.
                    const filter = groupFilter(data.group_by, group.key);
                    const label = groupLabel(t, data.group_by, group.key);
                    return (
                      <TableRow key={group.key}>
                        <TableCell className="font-medium">
                          {filter ? (
                            <button
                              type="button"
                              onClick={() => setParam(filter.param, filter.value)}
                              className="hover:text-primary focus-visible:ring-ring bidi-text cursor-pointer rounded-sm text-start hover:underline focus-visible:ring-2 focus-visible:outline-none"
                              dir="auto"
                            >
                              {label}
                            </button>
                          ) : (
                            <span className="bidi-text" dir="auto">
                              {label}
                            </span>
                          )}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">
                          {formatCount(group.sessions)}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">
                          {formatCount(group.pictured_sessions)}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">
                          {formatCount(group.failed_starts)}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">
                          {formatCount(group.ended_before_picture)}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">
                          {formatCount(group.heavy_buffering)}
                          {group.unverified_web_sessions > 0 ? (
                            <span className="text-muted-foreground ms-1 text-[0.6875rem]">
                              {t("web.admin.insights.problems.group.unverified", {
                                count: formatCount(group.unverified_web_sessions),
                              })}
                            </span>
                          ) : null}
                        </TableCell>
                        <TableCell className="text-end tabular-nums">
                          {formatCount(group.refused_starts)}
                        </TableCell>
                      </TableRow>
                    );
                  })}
                </TableBody>
              </Table>
            )}
            {pagination("groups", groupsPage)}
          </CardContent>
        </Card>

        <RecentProblems
          problems={problems}
          controls={
            showTimeline && (
              <ProblemDistribution
                data={data}
                selected={problemKind}
                onChange={(value) => setParam("problem_kind", value)}
              />
            )
          }
          pagination={pagination("problems", problemsPage)}
          emptyText={showTimeline && problemKind ? t("web.search.noMatches") : emptyText}
          onOpen={(id, trigger) => {
            detailTrigger.current = trigger;
            setOpenSessionId(id);
          }}
        />
        <RefusedStarts
          refusals={data.refusals}
          controls={
            showTimeline &&
            (refusalKind || refused.fault + refused.not_supported + refused.policy > 0) && (
              <ProblemDistribution
                data={data}
                refused
                selected={refusalKind}
                onChange={(value) => setParam("refusal_kind", value)}
              />
            )
          }
          pagination={pagination("refusals", refusalsPage)}
        />

        <SessionDetailSheet
          open={openSessionId !== null}
          onOpenChange={(open) => {
            if (open) return;
            setOpenSessionId(null);
            const trigger = detailTrigger.current;
            detailTrigger.current = null;
            if (trigger) window.requestAnimationFrame(() => trigger.focus());
          }}
          session={detailQuery.data ?? null}
          isLoading={openSessionId !== null && detailQuery.isLoading}
          loadError={openSessionId !== null ? detailQuery.error : undefined}
          onRetry={() => {
            void detailQuery.refetch();
          }}
          notFound={
            openSessionId !== null &&
            !detailQuery.isLoading &&
            !detailQuery.isError &&
            !detailQuery.data
          }
          hasPrevious={openIndex > 0}
          hasNext={openIndex >= 0 && openIndex < problems.length - 1}
          onPrevious={() => {
            const previous = problems[openIndex - 1];
            if (previous) setOpenSessionId(previous.session_id);
          }}
          onNext={() => {
            const next = problems[openIndex + 1];
            if (next) setOpenSessionId(next.session_id);
          }}
        />
      </div>
    </TooltipProvider>
  );
}

/** The Not supported card's body: the "not counted" line, then each reason with its clients. */
function NotSupportedReasons({
  reasons,
}: {
  reasons: AdminInsightsProblems["not_supported_reasons"];
}) {
  const t = useT();
  return (
    <div className="space-y-1.5">
      <div>{t("web.admin.insights.problems.card.notCounted")}</div>
      {reasons.length > 0 ? (
        <ul className="relative max-h-40 space-y-1.5 overflow-y-auto pe-1">
          {reasons.map((reason) => (
            <li key={reason.reason}>
              <div className="flex items-baseline justify-between gap-2">
                <span>{refusalReasonLabel(t, reason.reason)}</span>
                <span className="text-foreground font-semibold">{formatCount(reason.count)}</span>
              </div>
              <div className="bidi-text text-[0.6875rem]" dir="auto">
                {joinList(reason.clients.map((client) => displayName(t, client)))}
              </div>
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}
