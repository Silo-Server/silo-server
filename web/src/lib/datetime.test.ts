import { execFileSync } from "node:child_process";
import path from "node:path";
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

  it("follows the device to another time zone while the app is open", () => {
    // A process of its own: a test worker cannot change the zone it runs in.
    const script = `
      const { formatDate, formatTime } = await import(process.argv[1]);
      const evening = Date.parse("2026-07-01T23:00:00Z");
      const say = () => console.log(formatDate(evening) + " " + formatTime(evening, { hourCycle: "h23" }));
      const { now } = Date;
      const later = (ms) => (Date.now = () => now() + ms);
      say();
      process.env.TZ = "Europe/Berlin";
      later(5_000);
      say();
      // A formatter first asked for in the moment after a change, and again once back.
      process.env.TZ = "America/New_York";
      formatDate(evening, "medium");
      process.env.TZ = "Europe/Berlin";
      later(10_000);
      console.log(formatDate(evening, "medium"));
      // A browser that cannot name its zone keeps its own time.
      Intl.DateTimeFormat.prototype.resolvedOptions = () => ({ timeZone: "Etc/Unknown" });
      later(15_000);
      say();`;
    const said = execFileSync(
      process.execPath,
      ["--no-warnings", "--input-type=module", "-e", script, path.resolve("src/lib/datetime.ts")],
      { env: { ...process.env, TZ: "America/New_York", LC_ALL: "en_US.UTF-8" }, encoding: "utf8" },
    );
    expect(said.trim().split("\n")).toEqual([
      "7/1/2026 19:00",
      "7/2/2026 01:00",
      "Jul 2, 2026",
      "7/2/2026 01:00",
    ]);
  });

  it("reformats cached timestamps when clock preference, locale, or time zone changes", () => {
    const instant = Date.parse("2026-01-02T18:30:05.000Z");
    setAppLocale({ ...ENGLISH_APP_LOCALE, formatLocale: "en-US" });
    expect(formatTime(instant, { timeZone: "UTC" })).toMatch(/^6:30\sPM$/);
    expect(formatTime(instant, { timeZone: "UTC", second: "2-digit" })).toMatch(/^6:30:05\sPM$/);
    expect(formatTime(instant, { timeZone: "Europe/Berlin" })).toMatch(/^7:30\sPM$/);

    setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "24h" });
    expect(formatTime(instant, { timeZone: "UTC" })).toBe("18:30");

    setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "auto" });
    setAppLocale({ ...ENGLISH_APP_LOCALE, formatLocale: "en-GB" });
    expect(formatTime(instant, { timeZone: "UTC" })).toBe("18:30");
  });
});
