import { afterEach, describe, expect, it } from "vitest";

import { ENGLISH_APP_LOCALE, setAppLocale } from "@/lib/appLocale";
import { formatTime, setDateTimeFormatPreferences } from "@/lib/datetime";

const HALF_PAST_MIDNIGHT = new Date(2026, 0, 1, 0, 30);

afterEach(() => {
  setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "auto" });
  setAppLocale(ENGLISH_APP_LOCALE);
});

// A 24-hour clock keeps its leading zero ("00:30") where the locale's own
// short time has one, on the automatic clock as on the 24-hour setting
// (#5169). Intl's hour: "numeric" alone drops it ("0:30").
describe("formatTime", () => {
  it.each([
    { formatLocale: "en-GB", timeFormat: "auto", want: "00:30" },
    { formatLocale: "en-US", timeFormat: "24h", want: "00:30" },
    // Japanese writes its short time with a one-digit hour.
    { formatLocale: "ja-JP", timeFormat: "auto", want: "0:30" },
  ] as const)("$formatLocale, $timeFormat clock: $want", ({ formatLocale, timeFormat, want }) => {
    setAppLocale({ ...ENGLISH_APP_LOCALE, formatLocale });
    setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat });
    expect(formatTime(HALF_PAST_MIDNIGHT)).toBe(want);
  });
});
