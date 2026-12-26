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
