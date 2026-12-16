import { useMemo, useState } from "react";
import { Link, useSearchParams } from "react-router";
import { ChevronRight, RefreshCw, Search, X } from "lucide-react";
import { useQueryClient } from "@tanstack/react-query";

import type { AdminIssue, AdminIssueCounts } from "@/api/v2/adminIssues";
import { ISSUE_CATEGORIES, type IssueCategory, type IssueStatus } from "@/api/v2/issues";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useAdminIssueCounts, useAdminIssueQueue } from "@/hooks/queries/admin/issues";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { adminKeys } from "@/hooks/queries/keys";
import { useDebounce } from "@/hooks/useDebounce";
import { numberText, useT, type MessageKey } from "@/i18n";
import { formatRelativeTime } from "@/lib/date";
import { formatDateTime } from "@/lib/datetime";
import {
  issueCategoryLabel,
  issueTargetDetail,
  issueTargetName,
  issueTargetOfItem,
  issueTargetTitle,
  issueVersionLabel,
} from "@/lib/issueText";
import { cn } from "@/lib/utils";
import { EmptyPanel, RowsSkeleton } from "@/pages/admin-requests/queueParts";
import { IssueSheet } from "./IssueSheet";
import { IssueCategoryBadge, IssuePoster, TrackerStateBadge } from "./issueParts";

const SEARCH_DEBOUNCE_MS = 300;

const STATUS_TABS: { value: IssueStatus; label: MessageKey; empty: MessageKey }[] = [
  { value: "open", label: "web.issues.status.open", empty: "web.admin.issues.queue.empty.open" },
  {
    value: "resolved",
    label: "web.issues.status.resolved",
    empty: "web.admin.issues.queue.empty.resolved",
  },
  {
    value: "dismissed",
    label: "web.issues.status.dismissed",
    empty: "web.admin.issues.queue.empty.dismissed",
  },
];

function parseStatus(value: string | null): IssueStatus {
  return value === "resolved" || value === "dismissed" ? value : "open";
}

/**
 * The queue: a tab per status with its count, a search and category filter,
 * and the issues of the chosen status, newest first. `?status=` names the
 * tab and `?content_id=` limits it to one title (and a series' seasons and
 * episodes).
 */
export function IssueQueue() {
  const t = useT();
  const queryClient = useQueryClient();
  const [searchParams, setSearchParams] = useSearchParams();
  const status = parseStatus(searchParams.get("status"));
  const contentId = searchParams.get("content_id") || undefined;
  const openId = searchParams.get("issue") || null;
  const [category, setCategory] = useState<IssueCategory | "all">("all");
  const [search, setSearch] = useState("");
  const q = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const counts = useAdminIssueCounts();
  const [refreshing, setRefreshing] = useState(false);

  function updateParams(change: (params: URLSearchParams) => void) {
    const next = new URLSearchParams(searchParams);
    change(next);
    setSearchParams(next, { replace: true });
  }

  function refresh() {
    setRefreshing(true);
    void queryClient
      .invalidateQueries({ queryKey: adminKeys.issuesRoot() })
      .finally(() => setRefreshing(false));
  }

  const filtered = q !== "" || category !== "all" || contentId !== undefined;
  const queue = useAdminIssueQueue({
    status,
    category: category === "all" ? undefined : category,
    q,
    contentId,
  });

  return (
    <div className="space-y-4">
      {counts.data && !counts.data.enabled ? (
        <div className="border-border bg-muted/40 rounded-lg border px-4 py-3 text-sm">
          {t("web.admin.issues.queue.disabled", {
            link: (chunks) => (
              <Link to="/admin/settings/issues" className="underline underline-offset-2">
                {chunks}
              </Link>
            ),
          })}
        </div>
      ) : null}

      <Tabs
        value={status}
        onValueChange={(value) =>
          updateParams((params) => {
            if (value === "open") params.delete("status");
            else params.set("status", value);
          })
        }
      >
        <TabsList aria-label={t("web.admin.issues.queue.tabsLabel")}>
          {STATUS_TABS.map((tab) => (
            <TabsTrigger key={tab.value} value={tab.value} className="px-3">
              {t(tab.label)} <StatusCount status={tab.value} counts={counts.data} />
            </TabsTrigger>
          ))}
        </TabsList>
      </Tabs>

      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-[220px] flex-1 sm:max-w-sm">
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2"
            aria-hidden="true"
          />
          <Input
            type="search"
            aria-label={t("web.admin.issues.queue.searchLabel")}
            placeholder={t("web.admin.issues.queue.searchPlaceholder")}
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            className="h-8 ps-9 text-[0.8125rem]"
          />
        </div>
        <Select
          value={category}
          onValueChange={(value) => setCategory(value as IssueCategory | "all")}
        >
          <SelectTrigger
            size="sm"
            className="w-auto min-w-40"
            aria-label={t("web.admin.issues.queue.categoryLabel")}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">{t("web.admin.issues.queue.allCategories")}</SelectItem>
            {ISSUE_CATEGORIES.map((value) => (
              <SelectItem key={value} value={value}>
                {issueCategoryLabel(value)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {contentId ? (
          <Badge variant="outline" className="h-7 max-w-full gap-1.5 pe-1 text-xs">
            <TitleFilterLabel contentId={contentId} rows={queue.data?.pages} />
            <button
              type="button"
              aria-label={t("web.admin.issues.queue.clearTitleFilter")}
              className="hover:bg-accent rounded-sm p-0.5"
              onClick={() => updateParams((params) => params.delete("content_id"))}
            >
              <X className="h-3 w-3" />
            </button>
          </Badge>
        ) : null}
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="ms-auto"
          disabled={refreshing}
          onClick={refresh}
        >
          <RefreshCw aria-hidden="true" className={cn(refreshing && "animate-spin")} />
          {t("web.admin.issues.queue.refresh")}
        </Button>
      </div>

      <QueueList
        queue={queue}
        emptyText={t(STATUS_TABS.find((tab) => tab.value === status)!.empty)}
        filtered={filtered}
        selectedId={openId}
        onOpen={(issue) =>
          updateParams((params) => {
            params.set("issue", issue.id);
          })
        }
      />

      <IssueSheet
        id={openId}
        onOpenChange={(open) => {
          if (!open) {
            updateParams((params) => {
              params.delete("issue");
            });
          }
        }}
      />
    </div>
  );
}

function StatusCount({
  status,
  counts,
}: {
  status: IssueStatus;
  counts: AdminIssueCounts | undefined;
}) {
  if (!counts) return null;
  const count = counts[status];
  return (
    <span
      className={cn(
        "rounded-full px-1.5 text-xs tabular-nums",
        count > 0 && status === "open" ? "bg-primary text-primary-foreground" : "bg-foreground/10",
      )}
    >
      {count}
    </span>
  );
}

/**
 * The filter chip's text: "Issues for 1917", named from a row about the title
 * (or one of a series' seasons and episodes) or from the title itself, and
 * "Filtered to one title" until either is known.
 */
function TitleFilterLabel({
  contentId,
  rows,
}: {
  contentId: string;
  rows: { items: AdminIssue[] }[] | undefined;
}) {
  const t = useT();
  const item = useCatalogItemDetail(contentId);
  const issues = rows?.flatMap((page) => page.items) ?? [];
  const exact = issues.find((issue) => issue.target.content_id === contentId);
  const inSeries = issues.find((issue) => issue.target.series_id === contentId);
  let title: string | null = null;
  if (exact) title = issueTargetName(exact.target);
  else if (inSeries?.target.title) title = inSeries.target.title;
  else if (item.data) {
    const kind =
      item.data.type === "season" || item.data.type === "episode" ? item.data.type : "movie";
    title = issueTargetName(issueTargetOfItem(item.data, kind));
  }
  return (
    <span className="bidi-text truncate" dir="auto">
      {title
        ? t("web.admin.issues.queue.titleFilter", { title })
        : t("web.admin.issues.queue.titleFilterUnknown")}
    </span>
  );
}

function QueueList({
  queue,
  emptyText,
  filtered,
  selectedId,
  onOpen,
}: {
  queue: ReturnType<typeof useAdminIssueQueue>;
  emptyText: string;
  filtered: boolean;
  selectedId: string | null;
  onOpen: (issue: AdminIssue) => void;
}) {
  const t = useT();
  const rows = useMemo(() => queue.data?.pages.flatMap((page) => page.items) ?? [], [queue.data]);

  if (queue.isPending) return <RowsSkeleton />;
  if (queue.isError && rows.length === 0) {
    return (
      <EmptyPanel
        title={t("web.admin.issues.queue.loadFailed")}
        detail={queue.error instanceof Error ? queue.error.message : ""}
      >
        <Button variant="outline" size="sm" onClick={() => void queue.refetch()}>
          {t("common.tryAgain")}
        </Button>
      </EmptyPanel>
    );
  }
  if (rows.length === 0) {
    return (
      <EmptyPanel
        title={
          filtered ? t("web.admin.issues.queue.noMatches") : t("web.admin.issues.queue.allClear")
        }
        detail={filtered ? t("web.admin.issues.queue.noMatchesDetail") : emptyText}
      />
    );
  }

  return (
    <div className="space-y-3">
      <ul
        aria-label={t("web.admin.issues.queue.listLabel")}
        className={cn(
          "border-border bg-card divide-border divide-y overflow-hidden rounded-lg border transition-opacity",
          queue.isPlaceholderData && "opacity-60",
        )}
      >
        {rows.map((issue) => (
          <QueueRow
            key={issue.id}
            issue={issue}
            selected={selectedId === issue.id}
            onOpen={() => onOpen(issue)}
          />
        ))}
      </ul>
      {queue.isError ? (
        <p role="alert" className="text-destructive text-sm">
          {queue.error instanceof Error
            ? queue.error.message
            : t("web.admin.issues.queue.moreFailed")}
        </p>
      ) : null}
      {queue.hasNextPage ? (
        <Button
          variant="outline"
          disabled={queue.isFetchingNextPage}
          onClick={() => void queue.fetchNextPage()}
        >
          {queue.isFetchingNextPage
            ? t("web.admin.issues.queue.loadingMore")
            : t("web.admin.issues.queue.loadMore")}
        </Button>
      ) : null}
    </div>
  );
}

function QueueRow({
  issue,
  selected,
  onOpen,
}: {
  issue: AdminIssue;
  selected: boolean;
  onOpen: () => void;
}) {
  const t = useT();
  const detail = issueTargetDetail(issue.target);
  const hasVersions = issue.target.kind === "movie" || issue.target.kind === "episode";
  const baseTitle = issueTargetTitle(issue.target);
  const title =
    issue.target.year != null && issue.target.year > 0
      ? t("web.admin.issues.sheet.titleWithYear", {
          title: baseTitle,
          year: numberText(issue.target.year),
        })
      : baseTitle;
  const preview = issue.latest_description?.trim();
  const updatedTitle = formatDateTime(issue.updated_at, { dateStyle: "medium", seconds: false });
  return (
    <li>
      <button
        type="button"
        onClick={onOpen}
        aria-current={selected ? "true" : undefined}
        className={cn(
          "hover:bg-accent/50 group flex w-full items-center gap-3.5 px-4 py-3 text-start transition-colors",
          selected && "bg-accent/60",
        )}
      >
        <IssuePoster posterUrl={issue.poster_url} kind={issue.target.kind} className="w-10" />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
            <p className="bidi-text truncate text-sm font-semibold" dir="auto">
              {title}
            </p>
            {detail ? (
              <span className="text-muted-foreground bidi-text truncate text-xs" dir="auto">
                {detail}
              </span>
            ) : null}
          </div>
          {preview ? (
            <p className="text-muted-foreground line-clamp-1 text-xs" dir="auto">
              {preview}
            </p>
          ) : null}
          <div className="text-muted-foreground flex flex-wrap items-center gap-x-2.5 gap-y-1 text-xs">
            <IssueCategoryBadge category={issue.category} className="sm:hidden" />
            <TrackerStateBadge tracker={issue.tracker} className="sm:hidden" />
            {hasVersions ? <span>{issueVersionLabel(issue.version)}</span> : null}
            <span>{t("web.admin.issues.queue.reportCount", { count: issue.report_count })}</span>
            <span title={updatedTitle}>{formatRelativeTime(issue.updated_at)}</span>
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-2.5">
          <div className="hidden flex-col items-end gap-1 sm:flex">
            <IssueCategoryBadge category={issue.category} />
            <TrackerStateBadge tracker={issue.tracker} />
          </div>
          <ChevronRight
            className="text-muted-foreground/60 group-hover:text-foreground size-4 shrink-0 transition-colors"
            aria-hidden="true"
          />
        </div>
      </button>
    </li>
  );
}
