import type { ReactNode } from "react";

/** A line of status in a panel tab: a state the tab is in, or a failure. */
export function Notice({ children, busy = false }: { children: ReactNode; busy?: boolean }) {
  return (
    <p role="status" aria-busy={busy} className="px-4 py-3 text-sm">
      {children}
    </p>
  );
}
