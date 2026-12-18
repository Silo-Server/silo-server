import { useEffect } from "react";
import { TablePagination } from "@/components/ui/pagination";

import type { useProblemPage } from "./useProblemPage";
export function ProblemPagination({
  pagination,
  total,
  updating,
}: {
  pagination: ReturnType<typeof useProblemPage>;
  total: number;
  updating?: boolean;
}) {
  const { page, pageSize, onPageChange } = pagination;
  useEffect(() => {
    const last = Math.max(0, Math.ceil(total / pageSize) - 1);
    if (!updating && page > last) onPageChange(last);
  }, [page, pageSize, onPageChange, total, updating]);
  return (
    <TablePagination
      {...pagination}
      total={total}
      isFetching={updating}
      pageSizeOptions={[10, 25, 50, 100]}
      className="mt-4 flex-wrap"
    />
  );
}
