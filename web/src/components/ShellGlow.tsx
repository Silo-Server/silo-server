import { cn } from "@/lib/utils";

/**
 * The soft light along the top of the page. On desktop it dims to nothing at
 * the end edge: the scrollbar's reserved space beside it can only show the
 * plain page colour, so a glow that reached the edge would stop at a hard line.
 */
export function ShellGlow({ className }: { className: string }) {
  return (
    <div className="pointer-events-none fixed inset-x-0 top-0 z-0 h-96 lg:[mask-image:linear-gradient(calc(-90deg*var(--dir-sign)),transparent,black_16rem)]">
      <div className={cn("h-40 bg-gradient-to-b to-transparent blur-3xl", className)} />
    </div>
  );
}
