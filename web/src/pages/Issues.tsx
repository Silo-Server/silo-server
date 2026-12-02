import { useMemo } from "react";
import { Link, useSearchParams } from "react-router";
import { ChevronRight, Flag } from "lucide-react";

import type { IssueReport, IssueStatus } from "@/api/v2/issues";
import { IssueStatusBadge } from "@/components/issues/IssueStatusBadge";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useMyIssueReports } from "@/hooks/queries/issues";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useT, type MessageKey } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import {
  issueCategoryLabel,
  issueReportHref,
  issueTargetDetail,
  issueTargetTitle,
} from "@/lib/issueText";

type StatusFilter = IssueStatus | "all";

const FILTERS: { value: StatusFilter; label: MessageKey }[] = [
  { value: "all", label: "web.issues.list.filter.all" },
  { value: "open", label: "web.issues.status.open" },
  { value: "resolved", label: "web.issues.status.resolved" },
  { value: "dismissed", label: "web.issues.status.dismissed" },
];

function parseFilter(value: string | null): StatusFilter {
  return value === "open" || value === "resolved" || value === "dismissed" ? value : "all";
}

/** The viewer's issue reports, newest first. `?status=` filters them. */
export default function Issues() {
  const t = useT();
  useDocumentTitle(t("web.issues.page.title"));
  const [searchParams, setSearchParams] = useSearchParams();
  const filter = parseFilter(searchParams.get("status"));
  const reports = useMyIssueReports(filter === "all" ? undefined : filter);
  const rows = useMemo(
    () => reports.data?.pages.flatMap((page) => page.items) ?? [],
    [reports.data],
  );

  function setFilter(value: StatusFilter) {
    const next = new URLSearchParams(searchParams);
    if (value === "all") next.delete("status");
    else next.set("status", value);
    setSearchParams(next, { replace: true });
  }

  return (
    <div className="mx-auto w-full max-w-4xl px-4 py-8 sm:px-6">
      <div className="mb-2 flex items-center gap-2.5">
        <Flag className="h-6 w-6 sm:h-7 sm:w-7" aria-hidden="true" />
        <h1 className="text-2xl font-semibold sm:text-3xl">{t("web.issues.page.title")}</h1>
      </div>
      <p className="text-muted-foreground mb-6 text-sm">{t("web.issues.page.subtitle")}</p>

      <div
        role="group"
        aria-label={t("web.issues.list.filter.label")}
        className="mb-4 flex flex-wrap gap-1"
      >
        {FILTERS.map((option) => (
          <Button
            key={option.value}
            type="button"
            size="sm"
            variant={filter === option.value ? "secondary" : "ghost"}
            aria-pressed={filter === option.value}
            onClick={() => setFilter(option.value)}
          >
            {t(option.label)}
          </Button>
        ))}
      </div>

      {reports.isPending ? (
        <div className="space-y-2">
          {Array.from({ length: 4 }).map((_, index) => (
            <Skeleton key={index} className="h-16 rounded-lg" />
          ))}
        </div>
      ) : reports.isError && rows.length === 0 ? (
        <div className="border-border bg-card flex flex-col items-center gap-3 rounded-lg border px-4 py-10 text-center">
          <p className="text-sm">{t("web.issues.list.loadFailed")}</p>
          <Button variant="outline" size="sm" onClick={() => void reports.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : rows.length === 0 ? (
        <div className="border-border bg-card rounded-lg border px-4 py-10 text-center">
          <p className="text-sm font-semibold">
            {filter === "all" ? t("web.issues.list.empty.title") : t("web.issues.list.noMatches")}
          </p>
          {filter === "all" ? (
            <p className="text-muted-foreground mt-1 text-sm">
              {t("web.issues.list.empty.detail")}
            </p>
          ) : null}
        </div>
      ) : (
        <ul className="border-border bg-card divide-border divide-y overflow-hidden rounded-lg border">
          {rows.map((report) => (
            <IssueRow key={report.id} report={report} />
          ))}
        </ul>
      )}

      {reports.hasNextPage ? (
        <Button
          variant="outline"
          className="mt-4"
          disabled={reports.isFetchingNextPage}
          onClick={() => void reports.fetchNextPage()}
        >
          {reports.isFetchingNextPage
            ? t("web.issues.list.loadingMore")
            : t("web.issues.list.loadMore")}
        </Button>
      ) : null}
    </div>
  );
}

function IssueRow({ report }: { report: IssueReport }) {
  const t = useT();
  const detail = report.receipt ? null : issueTargetDetail(report.target);
  return (
    <li>
      <Link
        to={issueReportHref(report.id)}
        className="hover:bg-accent/50 flex items-center gap-3 px-4 py-3 transition-colors"
      >
        <div className="min-w-0 flex-1">
          <p className="bidi-text truncate text-sm font-medium" dir="auto">
            {report.receipt ? t("web.issues.receipt.title") : issueTargetTitle(report.target)}
          </p>
          <p className="text-muted-foreground truncate text-xs">
            {detail
              ? t("web.issues.list.rowDetail", {
                  detail,
                  category: issueCategoryLabel(report.category),
                  date: formatDate(report.created_at, "medium"),
                })
              : t("web.issues.list.rowDetailNoTarget", {
                  category: issueCategoryLabel(report.category),
                  date: formatDate(report.created_at, "medium"),
                })}
          </p>
        </div>
        <IssueStatusBadge status={report.status} />
        <ChevronRight className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
      </Link>
    </li>
  );
}
