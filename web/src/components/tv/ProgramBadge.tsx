import type { TVProgram } from "@/api/v2/tv";
import { useT, type Translate } from "@/i18n";
import { cn } from "@/lib/utils";

type Marked = Pick<TVProgram, "is_live" | "is_new" | "is_premiere">;

/** The one thing a title is marked with: a broadcast as it happens, while it is on; else a premiere or a first airing. */
function programBadge(program: Marked, onNow: boolean): "live" | "premiere" | "new" | null {
  if (onNow && program.is_live) return "live";
  if (program.is_premiere) return "premiere";
  return program.is_new ? "new" : null;
}

const TEXT = {
  live: "web.tv.detail.live",
  premiere: "web.tv.detail.premiere",
  new: "web.tv.onNow.new",
} as const;

/** The mark beside a program's title, the same in the guide, on a card and in the player. */
export function ProgramBadgeView({
  t,
  program,
  onNow,
  overPicture = false,
  className,
}: {
  t: Translate;
  program: Marked;
  onNow: boolean;
  /** Drawn over a picture of any brightness: a ground of its own, not a wash. */
  overPicture?: boolean;
  className?: string;
}) {
  const badge = programBadge(program, onNow);
  if (!badge) return null;
  return (
    <span
      data-testid="program-badge"
      className={cn(
        "inline-block shrink-0 rounded border px-1 text-[0.625rem] leading-4 font-bold uppercase",
        overPicture
          ? badge === "live"
            ? "bg-destructive-fill text-destructive-foreground border-transparent"
            : "border-white/30 bg-black/70 text-white"
          : badge === "live"
            ? "bg-destructive/10 text-destructive-label border-destructive/30"
            : "bg-info/10 text-info-label border-info/30",
        className,
      )}
    >
      {t(TEXT[badge])}
    </span>
  );
}

export function ProgramBadge(props: {
  program: Marked;
  onNow: boolean;
  overPicture?: boolean;
  className?: string;
}) {
  return <ProgramBadgeView {...props} t={useT()} />;
}
