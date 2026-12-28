import type { ReactNode } from "react";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { AdminInsightsProblems } from "@/hooks/queries/admin/insights";
import { exactAmount, useT, type Translate } from "@/i18n";
import { sessionProfileLabel } from "@/lib/adminSessionProfile";
import { formatAppVersion } from "@/lib/appVersion";
import { episodeOwnTitle } from "@/lib/episodeCardLabels";
import { cn } from "@/lib/utils";
import { PROBLEM_KINDS, REFUSAL_KINDS } from "./problemTimeline";

import { formatHistoryDuration } from "../admin-history/historyFormat";
import { episodeCode } from "../admin-users/detail/format";
import { activityMethodMeta } from "../adminActivityPresentation";
import { formatRatePercentNumber, formatShortTimestamp } from "./insightsHelpers";
import { displayName, formatCount, refusalReasonLabel } from "./problemsFormat";

type ProblemSession = AdminInsightsProblems["problems"][number];
type ProblemRefusal = AdminInsightsProblems["refusals"][number];

const EM_DASH = "—";

const PROBLEM_KIND_CLASSES: Record<ProblemSession["kind"], string> = {
  failed_start: "bg-destructive/10 text-destructive-label border-destructive/25",
  heavy_buffering: "bg-warning/10 text-warning-label border-warning/25",
  ended_before_picture: "bg-indigo-400/10 text-indigo-300 border-indigo-400/25",
};

const REFUSAL_KIND_CLASSES: Record<ProblemRefusal["kind"], string> = {
  fault: PROBLEM_KIND_CLASSES.failed_start,
  not_supported: PROBLEM_KIND_CLASSES.heavy_buffering,
  policy: PROBLEM_KIND_CLASSES.ended_before_picture,
};

function formatMs(t: Translate, ms: number): string {
  const seconds = Math.round(ms / 1000);
  return seconds <= 0
    ? t("web.admin.history.duration.seconds", { seconds: "0" })
    : formatHistoryDuration(seconds, t);
}

function problemEvidence(t: Translate, problem: ProblemSession): string {
  switch (problem.kind) {
    case "heavy_buffering": {
      const total = problem.played_ms + problem.stall_total_ms;
      return t("web.admin.insights.problems.evidence.stalled", {
        stall: formatMs(t, problem.stall_total_ms),
        played: formatMs(t, problem.played_ms),
        share: formatRatePercentNumber(total > 0 ? problem.stall_total_ms / total : 0),
      });
    }
    case "failed_start":
      if (!problem.failure_classification && problem.end_reason === "aborted") {
        return t("web.admin.insights.problems.evidence.serverEnded");
      }
      return t("web.admin.insights.problems.evidence.playerError", {
        classification:
          problem.failure_classification ?? t("web.admin.insights.problems.group.unknown"),
      });
    case "ended_before_picture":
      return t("web.admin.insights.problems.evidence.noPicture", {
        duration: formatMs(t, Date.parse(problem.ended_at) - Date.parse(problem.started_at)),
      });
  }
}

/** An episode leads with its series, with "S02E04 · Episode title" as the detail line. */
function rowTitle(row: {
  title: string;
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
  media_item_id: string;
}): { title: string; detail: string } {
  if (row.series_title) {
    const episodeTitle =
      row.title === row.series_title ? "" : episodeOwnTitle(row.episode_number, row.title);
    return {
      title: row.series_title,
      detail: [episodeCode(row.season_number, row.episode_number), episodeTitle]
        .filter(Boolean)
        .join(" · "),
    };
  }
  return { title: row.title || row.media_item_id || EM_DASH, detail: "" };
}

function TitleCell({ title, detail }: { title: string; detail: string }) {
  return (
    <span className="block max-w-[16rem] space-y-0.5">
      <span className="bidi-text block truncate font-medium" dir="auto" title={title}>
        {title}
      </span>
      {detail ? (
        <span
          className="text-muted-foreground bidi-text block truncate text-[0.6875rem]"
          dir="auto"
          title={detail}
        >
          {detail}
        </span>
      ) : null}
    </span>
  );
}

function WhoCell({
  t,
  row,
}: {
  t: Translate;
  row: Pick<
    ProblemSession,
    "user_id" | "user_name" | "profile_id" | "profile_name" | "watch_party_guest"
  >;
}) {
  const user = row.user_name;
  const profile = sessionProfileLabel(t, {
    ...row,
    username: user,
    user_id: Number(row.user_id),
  });
  return (
    <div className="space-y-0.5">
      <div className="bidi-text font-medium" dir="auto">
        {user}
      </div>
      {profile && profile !== user ? (
        <div className="text-muted-foreground bidi-text text-[0.6875rem]" dir="auto">
          {profile}
        </div>
      ) : null}
    </div>
  );
}

function ClientCell({
  t,
  row,
}: {
  t: Translate;
  row: Pick<ProblemSession, "client_name" | "client_version" | "client_build" | "device_model">;
}) {
  const version = formatAppVersion(row.client_version, row.client_build);
  const device = row.device_model;
  return (
    <div className="space-y-0.5">
      <div className="font-medium">{displayName(t, row.client_name)}</div>
      {version ? (
        <div className="text-muted-foreground text-[0.6875rem] tabular-nums">
          <bdi>{version}</bdi>
        </div>
      ) : null}
      {device && device !== "Unknown" ? (
        <div className="text-muted-foreground bidi-text text-[0.6875rem]" dir="auto">
          {device}
        </div>
      ) : null}
    </div>
  );
}

export function RecentProblems({
  problems,
  controls,
  pagination,
  emptyText,
  onOpen,
}: {
  problems: readonly ProblemSession[];
  controls: ReactNode;
  pagination: ReactNode;
  emptyText: string;
  onOpen: (sessionId: string, trigger: HTMLButtonElement | null) => void;
}) {
  const t = useT();
  return (
    <Card className="surface-panel rounded-2xl border-0">
      <CardHeader>
        <CardTitle
          id="recent-problems"
          role="heading"
          aria-level={2}
          tabIndex={-1}
          className="scroll-mt-28 text-sm font-bold lg:scroll-mt-12"
        >
          {t("web.admin.insights.problems.recentProblems")}
        </CardTitle>
      </CardHeader>
      <CardContent>
        {controls}
        {problems.length === 0 ? (
          <div className="text-muted-foreground py-10 text-center text-sm">{emptyText}</div>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("web.admin.insights.problems.column.when")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.problem")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.title")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.who")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.clientDevice")}</TableHead>
                <TableHead>{t("web.admin.history.column.method")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.evidence")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {problems.map((problem) => {
                const { title, detail } = rowTitle(problem);
                return (
                  <TableRow
                    key={`${problem.session_id}:${problem.kind}`}
                    className="cursor-pointer"
                    onClick={(event) =>
                      onOpen(problem.session_id, event.currentTarget.querySelector("button"))
                    }
                  >
                    <TableCell className="text-xs whitespace-nowrap tabular-nums">
                      {formatShortTimestamp(problem.started_at)}
                    </TableCell>
                    <TableCell>
                      <Badge variant="outline" className={cn(PROBLEM_KIND_CLASSES[problem.kind])}>
                        {Object.hasOwn(PROBLEM_KINDS, problem.kind)
                          ? t(PROBLEM_KINDS[problem.kind].label)
                          : problem.kind}
                      </Badge>
                    </TableCell>
                    <TableCell>
                      {/* A click on the button bubbles to the row, which opens the detail. */}
                      <button
                        type="button"
                        className="focus-visible:ring-ring cursor-pointer rounded-sm text-start focus-visible:ring-2 focus-visible:outline-none"
                      >
                        <TitleCell title={title} detail={detail} />
                      </button>
                    </TableCell>
                    <TableCell>
                      <WhoCell t={t} row={problem} />
                    </TableCell>
                    <TableCell>
                      <ClientCell t={t} row={problem} />
                    </TableCell>
                    <TableCell className="text-xs">
                      {problem.play_method
                        ? activityMethodMeta(problem.play_method).label
                        : EM_DASH}
                    </TableCell>
                    <TableCell className="min-w-[14rem] text-xs">
                      {problemEvidence(t, problem)}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
        {pagination}
      </CardContent>
    </Card>
  );
}

/**
 * Under a list the server cut at its limit: "newest" for a list ordered by time,
 * "groups" for the group table, which is ordered by session count.
 */
export function TruncationNote({ kind, limit }: { kind: "newest" | "groups"; limit: number }) {
  const t = useT();
  return (
    <p className="text-muted-foreground mt-3 text-xs">
      {t(
        kind === "newest"
          ? "web.admin.insights.problems.truncated.newest"
          : "web.admin.insights.problems.truncated.groups",
        { amount: exactAmount(limit), limit: formatCount(limit) },
      )}
    </p>
  );
}

export function RefusedStarts({
  refusals,
  controls,
  pagination,
}: {
  refusals: readonly ProblemRefusal[];
  controls: ReactNode;
  pagination: ReactNode;
}) {
  const t = useT();
  if (refusals.length === 0 && !controls) return pagination;
  return (
    <Card className="surface-panel rounded-2xl border-0">
      <CardHeader>
        <CardTitle
          id="refused-starts"
          role="heading"
          aria-level={2}
          tabIndex={-1}
          className="scroll-mt-28 text-sm font-bold lg:scroll-mt-12"
        >
          {t("web.admin.insights.problems.refusedStarts")}
        </CardTitle>
      </CardHeader>
      <CardContent>
        {controls}
        {refusals.length === 0 ? (
          <div className="text-muted-foreground py-10 text-center text-sm">
            {t("web.search.noMatches")}
          </div>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("web.admin.insights.problems.column.last")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.reason")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.kind")}</TableHead>
                <TableHead className="text-end">
                  {t("web.admin.insights.problems.column.times")}
                </TableHead>
                <TableHead>{t("web.admin.insights.problems.column.title")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.who")}</TableHead>
                <TableHead>{t("web.admin.insights.problems.column.clientDevice")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {refusals.map((refusal) => {
                const { title, detail } = rowTitle(refusal);
                return (
                  <TableRow
                    key={[
                      refusal.reason,
                      refusal.kind,
                      refusal.user_id,
                      refusal.profile_id,
                      refusal.media_item_id,
                      refusal.client_name,
                      refusal.device_platform,
                      refusal.device_model,
                    ].join(":")}
                  >
                    <TableCell className="text-xs whitespace-nowrap tabular-nums">
                      {formatShortTimestamp(refusal.last_at)}
                    </TableCell>
                    <TableCell className="text-xs">
                      {refusalReasonLabel(t, refusal.reason)}
                    </TableCell>
                    <TableCell className="text-xs">
                      <Badge variant="outline" className={REFUSAL_KIND_CLASSES[refusal.kind]}>
                        {Object.hasOwn(REFUSAL_KINDS, refusal.kind)
                          ? t(REFUSAL_KINDS[refusal.kind].label)
                          : refusal.kind}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-end tabular-nums">
                      {formatCount(refusal.count)}
                    </TableCell>
                    <TableCell>
                      <TitleCell title={title} detail={detail} />
                    </TableCell>
                    <TableCell>
                      <WhoCell t={t} row={refusal} />
                    </TableCell>
                    <TableCell>
                      <ClientCell t={t} row={refusal} />
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
        {pagination}
      </CardContent>
    </Card>
  );
}
