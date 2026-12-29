import type { TVChannel } from "@/api/v2/tv";
import { useT } from "@/i18n";
import { useUnplayable } from "@/lib/tv/unplayable";
import { cn } from "@/lib/utils";

/** Says a channel cannot be played by anyone. It stays in every list, dimmed. */
export function UnplayableMark({
  channel,
  className,
}: {
  channel: Pick<TVChannel, "id" | "unplayable">;
  className?: string;
}) {
  const t = useT();
  const unplayable = useUnplayable(channel);
  if (!unplayable) return null;
  return (
    <span
      data-testid="unplayable-mark"
      className={cn(
        "border-border text-muted-foreground shrink-0 rounded-md border px-1.5 py-0.5 text-[0.625rem] font-semibold whitespace-nowrap",
        className,
      )}
    >
      {t("web.tv.live.unplayable")}
    </span>
  );
}
