import { useState } from "react";
// Change the offset before issuing a query with narrower filters. Keep each
// table's page size when switching ranges and drilling into a group.
export function useProblemPage(
  filters: readonly unknown[],
  pageSize: number,
  onPageSizeChange: (size: number) => void,
) {
  const scope = JSON.stringify([filters, pageSize]);
  const [state, setState] = useState<{
    scope: string;
    page: number;
    asOf?: string;
  }>({ scope, page: 0 });
  const page = state.scope === scope ? state.page : 0;
  if (state.scope !== scope) setState({ scope, page });
  return {
    page,
    pageSize,
    offset: page * pageSize,
    asOf: page > 0 ? state.asOf : undefined,
    onPageChange: (next: number, asOf?: string) => setState({ scope, page: next, asOf }),
    onPageSizeChange,
  };
}
