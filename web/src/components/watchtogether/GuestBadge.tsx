import { useT } from "@/i18n";

/** Marks someone in a Watch Party who has no account. */
export function GuestBadge() {
  const t = useT();
  return (
    <span className="text-muted-foreground shrink-0 rounded-full border border-white/10 px-1.5 py-0.5 text-[0.625rem] font-semibold tracking-wide uppercase">
      {t("web.watchTogether.guests.badge")}
    </span>
  );
}
