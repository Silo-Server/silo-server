import type { ComponentProps } from "react";
import { Badge } from "@/components/ui/badge";
import { knownPhase, type RequestPhase } from "@/lib/requestSystem";
import { cn } from "@/lib/utils";

type BadgeProps = ComponentProps<typeof Badge>;

// Theme variants only, like RequestStatusBadge: the one phase that needs a
// person is the destructive one, and closed requests recede.
const PHASE_STYLES: Record<RequestPhase, Pick<BadgeProps, "variant" | "className">> = {
  waiting: { variant: "outline" },
  working: { variant: "secondary" },
  done: { variant: "secondary" },
  attention: { variant: "destructive" },
  ended: { variant: "outline", className: "text-muted-foreground" },
  removed: { variant: "outline", className: "text-muted-foreground" },
};
const UNKNOWN_PHASE = PHASE_STYLES.ended;

/**
 * Where a request run by a plugin stands: the plugin's own words, colored by
 * phase. A phase these screens don't know is drawn neutrally.
 */
export function RequestPhaseBadge({
  phase,
  label,
  overlay = false,
  className,
}: {
  phase: string;
  label: string;
  /** Keeps the badge legible on top of poster artwork. */
  overlay?: boolean;
  className?: string;
}) {
  const known = knownPhase(phase);
  const style = known ? PHASE_STYLES[known] : UNKNOWN_PHASE;
  return (
    <Badge
      variant={style.variant}
      data-request-phase={phase}
      title={label}
      className={cn(
        "max-w-full",
        style.className,
        // An outline badge is transparent, so over artwork it needs its own backing.
        overlay && "shadow-sm backdrop-blur-md",
        overlay && style.variant === "outline" && "bg-background/85",
        className,
      )}
    >
      <span dir="auto" className="truncate">
        {label}
      </span>
    </Badge>
  );
}
