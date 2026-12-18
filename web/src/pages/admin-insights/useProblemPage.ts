import { useState } from "react";

// The first page has no cursor. Keep one opaque cursor per subsequent page
// in this table's current scope so Previous can revisit the prior boundary.
export function useProblemPage(
  filters: readonly unknown[],
  pageSize: number,
  onPageSizeChange: (size: number) => void,
) {
  const scope = JSON.stringify([filters, pageSize]);
  const [state, setState] = useState<{ scope: string; cursors: string[] }>({ scope, cursors: [] });
  const cursors = state.scope === scope ? state.cursors : [];
  if (state.scope !== scope) setState({ scope, cursors });
  return {
    page: cursors.length,
    pageSize,
    cursor: cursors.at(-1),
    onPageChange(next: number, nextCursor?: string) {
      if (next >= 0 && next < cursors.length) {
        setState({ scope, cursors: cursors.slice(0, next) });
      } else if (next === cursors.length + 1 && nextCursor) {
        setState({ scope, cursors: [...cursors, nextCursor] });
      }
    },
    onPageSizeChange,
  };
}
