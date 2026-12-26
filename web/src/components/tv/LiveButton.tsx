import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

/** Keep the live point beside the timeline on both kinds of channel. */
export function LiveButton({
  atLive,
  canGoCloser = false,
  onGoLive,
}: {
  atLive: boolean;
  /** The picture follows live from further back than it has to: the press closes that. */
  canGoCloser?: boolean;
  onGoLive: () => void;
}) {
  const t = useT();
  const inert = atLive && !canGoCloser;
  return (
    <button
      type="button"
      data-testid="live-button"
      // At live it says so and does nothing; behind, it is the way back.
      onClick={inert ? undefined : onGoLive}
      aria-disabled={inert}
      // The press target is a full 44 px; the pill inside it is smaller.
      className={cn(
        // The ring is the pill's: the 44 px box around it draws none of its own.
        "group/live inline-flex min-h-11 max-w-[46%] min-w-11 items-center justify-center rounded-full outline-none focus-visible:shadow-none",
        inert && "cursor-default",
      )}
    >
      <span
        className={cn(
          "inline-flex items-center gap-1.5 rounded-full px-2 py-1.5 text-[0.6875rem] font-bold tracking-wide uppercase group-focus-visible/live:ring-2 group-focus-visible/live:ring-[var(--hud-paper)] group-focus-visible/live:ring-offset-2 group-focus-visible/live:ring-offset-black sm:px-3",
          atLive
            ? "bg-[var(--hud-lamp)] text-[var(--hud-lamp-ink)]"
            : // Unlit, so it does not read as the lit one where the accent is near white.
              "bg-white/15 text-[var(--hud-paper)] ring-1 ring-white/40 ring-inset group-hover/live:bg-white/25",
        )}
      >
        <span
          aria-hidden="true"
          className={cn(
            "size-2 shrink-0 rounded-full",
            atLive ? "bg-[var(--hud-lamp-ink)]" : "bg-[var(--hud-paper)]/50",
          )}
        />
        <span dir="auto" className="line-clamp-2 [overflow-wrap:anywhere]">
          {atLive ? t("web.tv.player.live") : t("web.tv.player.goLive")}
        </span>
      </span>
    </button>
  );
}
