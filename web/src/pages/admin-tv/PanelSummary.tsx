import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

/**
 * The line of a panel that opens: its title, and while it is closed the few
 * facts most often looked for in it. Its `details` is a `group`.
 */
export function PanelSummary({
  title,
  facts,
  large = false,
}: {
  title: ReactNode;
  facts: readonly (string | undefined)[];
  /** The title of a panel of its own, not of a part of one. */
  large?: boolean;
}) {
  const said = facts.filter((fact) => fact !== undefined);
  return (
    <summary
      className={cn(
        "focus-visible:ring-ring/50 cursor-pointer rounded-md font-semibold outline-none focus-visible:ring-[3px] max-lg:min-h-11 max-lg:content-center",
        large ? "text-base" : "text-sm",
      )}
    >
      {title}
      {said.length > 0 ? (
        <span className="text-muted-foreground ms-3 inline-block text-sm font-normal group-open:hidden">
          {said.join(" · ")}
        </span>
      ) : null}
    </summary>
  );
}
