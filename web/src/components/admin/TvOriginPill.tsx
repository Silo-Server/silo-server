import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

/**
 * Marks a play that a client started from a TV channel rather than from the
 * library (`origin: "tv"`). Renders nothing for a library play or a row from a
 * server that does not say, so it can sit in any badge row unconditionally.
 */
export function TvOriginPill({
  origin,
  className,
}: {
  origin?: "library" | "tv" | null;
  className?: string;
}) {
  const t = useT();
  if (origin !== "tv") return null;
  // The feature's own name, from its one key: a bare "TV" beside a client
  // name reads as the kind of device.
  return (
    <span
      className={cn(
        "border-border bg-secondary text-secondary-foreground inline-flex shrink-0 rounded border px-1.5 py-0.5 text-[0.5625rem] font-semibold",
        className,
      )}
      title={t("web.admin.tv.origin.title", { label: t("web.tv.title") })}
    >
      {t("web.tv.title")}
    </span>
  );
}
