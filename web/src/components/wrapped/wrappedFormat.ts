import { formatLocale } from "@/lib/appLocale";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";

export function duration(seconds: number) {
  if (seconds < 60) {
    return new Intl.NumberFormat(formatLocale(), {
      style: "unit",
      unit: "second",
      unitDisplay: "narrow",
    }).format(Math.ceil(seconds));
  }
  return formatRuntimeMinutes(Math.round(seconds / 60));
}

export function monthName(index: number, month: "long" | "short" | "narrow" = "long") {
  return new Intl.DateTimeFormat(formatLocale(), { month, calendar: "gregory" }).format(
    new Date(2000, index, 1),
  );
}

export function dayCount(days: number) {
  return new Intl.NumberFormat(formatLocale(), {
    style: "unit",
    unit: "day",
    unitDisplay: "long",
  }).format(days);
}

/** ISO weekday name, where 1 is Monday. */
export function weekdayName(iso: number) {
  return new Intl.DateTimeFormat(formatLocale(), {
    weekday: "long",
    calendar: "gregory",
    timeZone: "UTC",
  }).format(Date.UTC(2024, 0, iso));
}
