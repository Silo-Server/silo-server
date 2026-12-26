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
