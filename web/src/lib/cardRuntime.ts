import type { Translate } from "@/i18n";

/** "3h 36m": a length as short as a narrow card needs it; null when unknown. */
export function formatCardRuntime(t: Translate, minutes?: number | null) {
  if (!minutes || minutes <= 0) {
    return null;
  }
  const hours = Math.floor(minutes / 60);
  const remainingMinutes = minutes % 60;
  if (hours === 0) {
    return t("web.item.card.runtimeMinutes", { minutes: remainingMinutes });
  }
  return remainingMinutes === 0
    ? t("web.item.card.runtimeHours", { hours: hours })
    : t("web.item.card.runtimeHoursMinutes", {
        hours: hours,
        minutes: remainingMinutes,
      });
}
