import type { ReactNode } from "react";
import { ChevronLeft, ChevronRight, ChevronsLeft, ChevronsRight } from "lucide-react";

import { pageWindow } from "@/components/ui/pagination.utils";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { numberText, useT, type MessageKey } from "@/i18n";
import { cn } from "@/lib/utils";

const DEFAULT_PAGE_SIZE_OPTIONS = [25, 50, 100];

export interface TablePaginationProps {
  /** Zero-indexed current page. */
  page: number;
  pageSize: number;
  /** Total number of matching rows across all pages. */
  total: number;
  onPageChange: (page: number) => void;
  /** Cursor lists can move through visited pages or follow the next cursor only. */
  cursorPage?: { hasMore: boolean; rowCount: number };
  /** When provided, renders a rows-per-page selector. */
  onPageSizeChange?: (size: number) => void;
  pageSizeOptions?: number[];
  /**
   * The summary message when the rows are not "items", e.g. "Showing 1–25 of
   * 240 scans". It takes `count` (the total, choosing the plural), `from`,
   * `to` and `total` (as text) and a `<num>` tag around each number.
   */
  summaryKey?: MessageKey;
  /** Dims the summary while a background refetch is in flight. */
  isFetching?: boolean;
  className?: string;
}

export function TablePagination({
  page,
  pageSize,
  total,
  onPageChange,
  cursorPage,
  onPageSizeChange,
  pageSizeOptions = DEFAULT_PAGE_SIZE_OPTIONS,
  summaryKey = "web.ui.pagination.summary",
  isFetching = false,
  className,
}: TablePaginationProps) {
  const t = useT();
  if (total <= 0) return null;

  const pageCount = Math.max(1, Math.ceil(total / pageSize));
  const sequential = cursorPage !== undefined;
  const safePage = sequential ? page : Math.min(Math.max(page, 0), pageCount - 1);
  // The final cursor may contain fewer rows after retention changes the total.
  const to = cursorPage && !cursorPage.hasMore ? total : Math.min((safePage + 1) * pageSize, total);
  const from = cursorPage ? Math.max(1, to - cursorPage.rowCount + 1) : safePage * pageSize + 1;
  const window = sequential ? [] : pageWindow(safePage, pageCount);
  const num = (chunks: ReactNode) => (
    <span className="text-foreground font-medium tabular-nums">{chunks}</span>
  );
  const range = { from, to, total, num };
  const summaryText = t(summaryKey, { ...range, count: total });

  const goTo = (next: number) => {
    const clamped = sequential ? next : Math.min(Math.max(next, 0), pageCount - 1);
    if (clamped !== safePage) onPageChange(clamped);
  };

  return (
    <div
      className={cn(
        "flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between",
        className,
      )}
    >
      <div className="text-muted-foreground flex flex-wrap items-center gap-x-4 gap-y-2 text-xs">
        <span className={cn("transition-opacity", isFetching && "opacity-60")}>{summaryText}</span>
        {onPageSizeChange ? (
          <label className="flex items-center gap-2">
            <span className="hidden sm:inline">{t("web.ui.pagination.rows")}</span>
            <Select
              value={String(pageSize)}
              onValueChange={(value) => onPageSizeChange(Number(value))}
            >
              <SelectTrigger size="sm" className="h-8 w-[4.5rem] tabular-nums">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {pageSizeOptions.map((size) => (
                  <SelectItem key={size} value={String(size)} className="tabular-nums">
                    {size}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </label>
        ) : null}
      </div>

      {(sequential ? safePage > 0 || cursorPage.hasMore : pageCount > 1) ? (
        <nav aria-label={t("web.ui.pagination.label")} className="flex items-center gap-1">
          <Button
            variant="outline"
            size="icon-sm"
            onClick={() => goTo(0)}
            disabled={safePage === 0}
            aria-label={t("web.ui.pagination.first")}
          >
            <ChevronsLeft />
          </Button>
          <Button
            variant="outline"
            size="icon-sm"
            onClick={() => goTo(safePage - 1)}
            disabled={safePage === 0}
            aria-label={t("web.ui.pagination.previous")}
          >
            <ChevronLeft />
          </Button>

          <div className={cn("hidden items-center gap-1", !sequential && "sm:flex")}>
            {window.map((entry, index) =>
              entry === "ellipsis" ? (
                <span
                  key={`ellipsis-${index}`}
                  className="text-muted-foreground/60 px-1 text-sm select-none"
                  aria-hidden="true"
                >
                  {/* eslint-disable-next-line formatjs/no-literal-string-in-jsx -- a decorative gap between page numbers, hidden from assistive tech */}
                  {"…"}
                </span>
              ) : (
                <Button
                  key={entry}
                  variant={entry === safePage ? "default" : "ghost"}
                  size="icon-sm"
                  className="tabular-nums"
                  onClick={() => goTo(entry)}
                  aria-label={t("web.ui.pagination.page", { page: entry + 1 })}
                  aria-current={entry === safePage ? "page" : undefined}
                >
                  {numberText(entry + 1)}
                </Button>
              ),
            )}
          </div>
          <span
            className={cn(
              "text-muted-foreground px-2 text-xs tabular-nums",
              !sequential && "sm:hidden",
            )}
            aria-current={sequential ? "page" : undefined}
          >
            {sequential
              ? t("web.ui.pagination.page", { page: safePage + 1 })
              : t("web.ui.pagination.compact", {
                  page: safePage + 1,
                  pages: pageCount,
                })}
          </span>

          <Button
            variant="outline"
            size="icon-sm"
            onClick={() => goTo(safePage + 1)}
            disabled={sequential ? !cursorPage.hasMore : safePage >= pageCount - 1}
            aria-label={t("web.ui.pagination.next")}
          >
            <ChevronRight />
          </Button>
          {!sequential && (
            <Button
              variant="outline"
              size="icon-sm"
              onClick={() => goTo(pageCount - 1)}
              disabled={safePage >= pageCount - 1}
              aria-label={t("web.ui.pagination.last")}
            >
              <ChevronsRight />
            </Button>
          )}
        </nav>
      ) : null}
    </div>
  );
}
