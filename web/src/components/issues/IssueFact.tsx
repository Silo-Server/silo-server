import type { ReactNode } from "react";

/** One labelled fact in an issue's details, for viewers and admins alike. */
export function IssueFact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-muted-foreground text-xs">{label}</dt>
      <dd className="mt-0.5 text-sm break-words">{children}</dd>
    </div>
  );
}
