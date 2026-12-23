import type { AdminSession } from "@/api/types";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { isSiloDirectSession } from "@/pages/adminActivityPresentation";

/**
 * Marks a session whose media travels over a direct connection between the
 * device and the server. Renders nothing for every other session.
 */
export function SiloDirectBadge({
  session,
  className,
}: {
  session: Pick<AdminSession, "media_transport">;
  className?: string;
}) {
  const t = useT();
  if (!isSiloDirectSession(session)) {
    return null;
  }
  return (
    <span
      title={t("web.player.routeBadge.siloDirectTitle")}
      className={cn(
        "border-primary/20 bg-primary/10 text-primary inline-flex shrink-0 items-center rounded border px-1.5 py-0.5 text-[0.5625rem] font-semibold whitespace-nowrap",
        className,
      )}
    >
      {t("web.player.routeBadge.siloDirect")}
    </span>
  );
}
