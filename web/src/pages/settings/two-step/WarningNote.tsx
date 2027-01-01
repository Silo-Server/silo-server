import type { ReactNode } from "react";
import { TriangleAlert } from "lucide-react";

export function WarningNote({ role, children }: { role?: "alert"; children: ReactNode }) {
  return (
    <p
      role={role}
      className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-sm"
    >
      <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <span className="min-w-0 wrap-anywhere">{children}</span>
    </p>
  );
}
