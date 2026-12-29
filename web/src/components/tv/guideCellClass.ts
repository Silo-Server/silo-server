import type { ProgramKind } from "@/lib/tv/programKind";
import { cn } from "@/lib/utils";

import type { GuideCellContent } from "./guideCell";

/**
 * How a cell of a guide row looks: by whether it has a program, what kind,
 * and whether it is on now. The kind's colors show inside an element with
 * `data-guide-color="type"`, on a cell with its `data-kind`.
 */
export function guideCellClass({
  status,
  kind,
  onNow,
  past = false,
  selected,
}: {
  status: GuideCellContent["kind"];
  kind: ProgramKind | "other";
  onNow: boolean;
  past?: boolean;
  selected: boolean;
}): string {
  return cn(
    "focus-visible:ring-ring absolute cursor-pointer overflow-clip rounded-lg border outline-none focus-visible:z-10 focus-visible:ring-2",
    status === "program"
      ? onNow
        ? "bg-surface-raised text-foreground border-[var(--channel-accent,var(--primary))]/60"
        : "bg-surface border-border hover:bg-surface-hover"
      : status === "block"
        ? // A run of short programs: the channel's colour, faintly, inside a dashed edge.
          "text-foreground border-dashed border-[color-mix(in_srgb,var(--channel-accent,var(--muted-foreground))_60%,var(--border))] bg-[color-mix(in_srgb,var(--channel-tile,var(--muted-foreground))_13%,var(--card))] hover:bg-[color-mix(in_srgb,var(--channel-tile,var(--muted-foreground))_20%,var(--card))]"
        : status === "unlisted"
          ? // The channel plays; there is only nothing to say of what.
            "border-border/50 text-muted-foreground bg-transparent"
          : "border-border/60 text-muted-foreground bg-card bg-[repeating-linear-gradient(135deg,transparent_0_7px,var(--border)_7px_8px)]",
    // Tinted by type: a wash of the kind's color and an edge of it at the
    // cell's start. The text stays the page's own, on a surface still
    // mostly its own; the kind is named in the menu and the details.
    kind !== "other" &&
      "in-data-[guide-color=type]:border-s-[3px] in-data-[guide-color=type]:border-s-[var(--kind-accent)] in-data-[guide-color=type]:bg-[color-mix(in_srgb,var(--kind)_16%,var(--surface))] in-data-[guide-color=type]:hover:bg-[color-mix(in_srgb,var(--kind)_24%,var(--surface))]",
    // On now: more of it, so that the program is the brightest of its row.
    kind !== "other" &&
      onNow &&
      "in-data-[guide-color=type]:bg-[color-mix(in_srgb,var(--kind)_28%,var(--surface))] in-data-[guide-color=type]:hover:bg-[color-mix(in_srgb,var(--kind)_34%,var(--surface))]",
    past && "text-muted-foreground",
    selected && "ring-primary z-[5] ring-2",
  );
}
