import { PROBLEM_PAGE_SIZES } from "./useProblemPreferences";
import { useEffect } from "react";
import { TablePagination } from "@/components/ui/pagination";

import type { useProblemPage } from "./useProblemPage";
export function ProblemPagination({
  pagination,
  total,
  updating,
  pageInfo,
  before,
  rowCount,
}: {
  pagination: ReturnType<typeof useProblemPage>;
  total: number;
  updating?: boolean;
  pageInfo: { has_more: boolean; next_cursor?: string };
  before: number;
  rowCount: number;
}) {
  const { page, onPageChange } = pagination;
  useEffect(() => {
    // A retention sweep can remove every row after a saved cursor.
    if (!updating && page > 0 && rowCount === 0) onPageChange(0);
  }, [page, rowCount, onPageChange, updating]);
  if (total <= 0 || rowCount === 0) return null;
  return (
    <fieldset disabled={updating} className="min-w-0 disabled:opacity-60">
      <TablePagination
        {...pagination}
        onPageChange={(next) => {
          if (!updating) onPageChange(next, pageInfo.next_cursor);
        }}
        onPageSizeChange={(size) => {
          if (!updating) pagination.onPageSizeChange(size);
        }}
        total={total}
        cursorPage={{ hasMore: pageInfo.has_more && !!pageInfo.next_cursor, before, rowCount }}
        pageSizeOptions={PROBLEM_PAGE_SIZES}
        className="mt-4 flex-wrap"
      />
    </fieldset>
  );
}
