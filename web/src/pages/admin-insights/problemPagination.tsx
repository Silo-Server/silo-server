import { PROBLEM_PAGE_SIZES } from "./useProblemPreferences";
import { useEffect } from "react";
import { TablePagination } from "@/components/ui/pagination";

import type { useProblemPage } from "./useProblemPage";
export function ProblemPagination({
  pagination,
  total,
  updating,
  asOf,
}: {
  pagination: ReturnType<typeof useProblemPage>;
  total: number;
  updating?: boolean;
  asOf?: string;
}) {
  const { page, pageSize, onPageChange } = pagination;
  useEffect(() => {
    const last = Math.max(0, Math.ceil(total / pageSize) - 1);
    if (!updating && page > last) onPageChange(last, asOf);
  }, [page, pageSize, onPageChange, total, updating, asOf]);
  if (total <= 0) return null;
  return (
    <fieldset disabled={updating} className="min-w-0 disabled:opacity-60">
      <TablePagination
        {...pagination}
        onPageChange={(next) => {
          if (!updating) onPageChange(next, asOf);
        }}
        onPageSizeChange={(size) => {
          if (!updating) pagination.onPageSizeChange(size);
        }}
        total={total}
        pageSizeOptions={PROBLEM_PAGE_SIZES}
        className="mt-4 flex-wrap"
      />
    </fieldset>
  );
}
