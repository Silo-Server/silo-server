/**
 * Preference-aware date/time display formatting.
 *
 * All UI code that renders an absolute date or clock time should go through
 * these helpers instead of calling `toLocale*String` directly, so the
 * per-user date/time format settings (issue #303) apply consistently.
 *
 * Preferences live in module state so plain (non-React) helpers can format
 * correctly; `DateTimeFormatProvider` keeps this state in sync with the
 * persisted settings, and `useDateTimeFormat` lets components subscribe.
 * Formats use the app locale (lib/appLocale); the preferences decide only the
 * field order and the clock.
 */

// Relative with its extension: datetime.test.ts imports this file in plain
// Node (to set a time zone), which resolves neither "@/" nor extensionless paths.
import { formatLocale, pinnedLocaleUnlessLocalized, subscribeAppLocale } from "./appLocale.ts";

export const DATE_FORMAT_PREFERENCES = ["auto", "DD/MM/YYYY", "MM/DD/YYYY", "YYYY-MM-DD"] as const;
export const TIME_FORMAT_PREFERENCES = ["auto", "12h", "24h"] as const;

export type DateFormatPreference = (typeof DATE_FORMAT_PREFERENCES)[number];
export type TimeFormatPreference = (typeof TIME_FORMAT_PREFERENCES)[number];

export interface DateTimeFormatPreferences {
  dateFormat: DateFormatPreference;
  timeFormat: TimeFormatPreference;
}

const DEFAULT_PREFERENCES: DateTimeFormatPreferences = {
  dateFormat: "auto",
  timeFormat: "auto",
};

export function parseDateFormatPreference(value: string | null | undefined): DateFormatPreference {
  return DATE_FORMAT_PREFERENCES.includes(value as DateFormatPreference)
    ? (value as DateFormatPreference)
    : "auto";
}

export function parseTimeFormatPreference(value: string | null | undefined): TimeFormatPreference {
  return TIME_FORMAT_PREFERENCES.includes(value as TimeFormatPreference)
    ? (value as TimeFormatPreference)
    : "auto";
}

let preferences: DateTimeFormatPreferences = DEFAULT_PREFERENCES;
const listeners = new Set<() => void>();

export function getDateTimeFormatPreferences(): DateTimeFormatPreferences {
  return preferences;
}

export function setDateTimeFormatPreferences(next: DateTimeFormatPreferences): void {
  if (next.dateFormat === preferences.dateFormat && next.timeFormat === preferences.timeFormat) {
    return;
  }
  preferences = { dateFormat: next.dateFormat, timeFormat: next.timeFormat };
  notifyListeners();
}

function notifyListeners(): void {
  for (const listener of listeners) {
    listener();
  }
}

// A new app locale reformats every date, so subscribers get a new snapshot
// even though the preferences themselves did not change.
subscribeAppLocale(() => {
  preferences = { ...preferences };
  notifyListeners();
});

export function subscribeDateTimeFormatPreferences(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/**
 * Locale whose composed date formats ("Jun 5, 2026" vs "5 Jun 2026") match the
 * preferred day/month order. Returns the app's format locale for "auto" and
 * for ISO, which has no month-name form and falls back to locale ordering.
 * Once dates come out in a non-English interface language, month names follow
 * that language and so does their order: no locale puts German month names
 * first.
 * Use for fragments like `d.toLocaleDateString(preferredDateLocale(), { month: "short", day: "numeric" })`.
 */
export function preferredDateLocale(): string | undefined {
  switch (preferences.dateFormat) {
    case "DD/MM/YYYY":
      return pinnedLocaleUnlessLocalized("en-GB");
    case "MM/DD/YYYY":
      return pinnedLocaleUnlessLocalized("en-US");
    default:
      return formatLocale();
  }
}

const CALENDAR_DATE_PATTERN = /^(\d{4})-(\d{2})-(\d{2})$/;

/**
 * Parse a `YYYY-MM-DD` calendar date (air, release, and birth dates) as local
 * midnight, so it shows the same day in every time zone. `new Date("2026-10-18")`
 * reads it as UTC midnight instead, which is still Oct 17 west of UTC.
 * Returns null when the value is not a calendar date or names a day that does
 * not exist on the local calendar.
 */
export function parseCalendarDate(value: string | null | undefined): Date | null {
  const match = value ? CALENDAR_DATE_PATTERN.exec(value) : null;
  if (!match) {
    return null;
  }
  const year = Number(match[1]);
  const month = Number(match[2]) - 1;
  const day = Number(match[3]);
  const date = new Date(year, month, day);
  // The constructor reads years 0-99 as 1900-1999; setFullYear does not.
  date.setFullYear(year, month, day);
  return date.getFullYear() === year && date.getMonth() === month && date.getDate() === day
    ? date
    : null;
}

function toDate(value: Date | string | number): Date | null {
  if (typeof value === "string" && CALENDAR_DATE_PATTERN.test(value)) {
    return parseCalendarDate(value);
  }
  const date = value instanceof Date ? value : new Date(value);
  return Number.isNaN(date.getTime()) ? null : date;
}

function pad2(value: number): string {
  return String(value).padStart(2, "0");
}

/**
 * Format a calendar date. A `YYYY-MM-DD` string shows that day in every time
 * zone (see parseCalendarDate).
 * - "numeric": all-digit form, honoring the exact preferred pattern.
 * - "medium": abbreviated month name ("Jun 5, 2026" / "5 Jun 2026"); the
 *   YYYY-MM-DD preference always renders ISO digits since it has no
 *   month-name form.
 */
export function formatDate(
  value: Date | string | number,
  style: "numeric" | "medium" = "numeric",
): string {
  const date = toDate(value);
  if (!date) {
    return "";
  }
  const { dateFormat } = preferences;
  if (dateFormat === "YYYY-MM-DD") {
    return `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(date.getDate())}`;
  }
  if (style === "numeric") {
    switch (dateFormat) {
      case "DD/MM/YYYY":
        return `${pad2(date.getDate())}/${pad2(date.getMonth() + 1)}/${date.getFullYear()}`;
      case "MM/DD/YYYY":
        return `${pad2(date.getMonth() + 1)}/${pad2(date.getDate())}/${date.getFullYear()}`;
      default:
        return cachedFormat(formatLocale()).format(date);
    }
  }
  return cachedFormat(preferredDateLocale(), MEDIUM_DATE_OPTIONS).format(date);
}

const MEDIUM_DATE_OPTIONS: Intl.DateTimeFormatOptions = {
  month: "short",
  day: "numeric",
  year: "numeric",
};

/** Whether this browser can show times in `zone`. */
export function isUsableTimeZone(zone: string): boolean {
  try {
    new Intl.DateTimeFormat(undefined, { timeZone: zone });
    return true;
  } catch {
    return false;
  }
}

const ZONE_READ_MS = 1_000;
let deviceZone: { name?: string; readAtMs: number } = { readAtMs: -Infinity };

/**
 * The IANA zone this device is set to. Undefined when the browser reports
 * none, or a name it does not take back ("Etc/Unknown"). It can change while
 * the app is open. Asking builds a formatter, so it is asked at most once a
 * second.
 */
function reportedTimeZone(): string | undefined {
  const nowMs = Date.now();
  if (Math.abs(nowMs - deviceZone.readAtMs) >= ZONE_READ_MS) {
    const { timeZone } = Intl.DateTimeFormat().resolvedOptions();
    const name = timeZone && isUsableTimeZone(timeZone) ? timeZone : undefined;
    deviceZone = { name, readAtMs: nowMs };
  }
  return deviceZone.name;
}

/** The IANA zone this device is set to, `UTC` when the browser names none. */
export function deviceTimeZone(): string {
  return reportedTimeZone() ?? "UTC";
}

const MAX_FORMATTERS = 128;
const formatters = new Map<string, Intl.DateTimeFormat>();

/**
 * A formatter for these options, kept for the next call: building one costs
 * far more than using it. A formatter keeps the zone it was built in, so one
 * whose options name none is built in, and kept for, the zone the device is in.
 */
export function cachedFormat(
  locale: string | undefined,
  options: Intl.DateTimeFormatOptions = {},
): Intl.DateTimeFormat {
  const zoned = { ...options, timeZone: options.timeZone ?? reportedTimeZone() };
  const key = `${locale ?? ""}\0${JSON.stringify(zoned)}`;
  let formatter = formatters.get(key);
  if (!formatter) {
    formatter = new Intl.DateTimeFormat(locale, zoned);
    if (formatters.size >= MAX_FORMATTERS) formatters.delete(formatters.keys().next().value!);
    formatters.set(key, formatter);
  }
  return formatter;
}

/**
 * Format a clock time, honoring the 12h/24h preference. Extra Intl options
 * (e.g. `{ second: "2-digit" }`) are merged over the `hour`/`minute` defaults.
 */
export function formatTime(
  value: Date | string | number,
  options?: Intl.DateTimeFormatOptions,
): string {
  const date = toDate(value);
  if (!date) {
    return "";
  }
  const merged: Intl.DateTimeFormatOptions = {
    hour: "numeric",
    minute: "2-digit",
    ...options,
  };
  const { timeFormat } = preferences;
  const locale = formatLocale();
  if (timeFormat === "12h") {
    merged.hourCycle = "h12";
  } else if (timeFormat === "24h") {
    merged.hourCycle = "h23";
  }
  // h23 alone doesn't guarantee zero-padding in every locale; 24h convention
  // is "09:04". The automatic clock pads where the locale's own short time
  // does (#5169). Callers may still override with an explicit hour option.
  if (
    !options?.hour &&
    (timeFormat === "24h" || (timeFormat === "auto" && localePadsHour(locale)))
  ) {
    merged.hour = "2-digit";
  }
  return cachedFormat(locale, merged).format(date);
}

const localePadsHourCache = new Map<string, boolean>();

/**
 * Whether the locale writes its own short clock time with a two-digit hour:
 * "01:30" in en-GB and de, "1:30" in ja and en-US. Intl's `hour: "numeric"`
 * drops the zero even where the locale's own pattern keeps it.
 */
function localePadsHour(locale: string | undefined): boolean {
  const key = locale ?? "";
  let pads = localePadsHourCache.get(key);
  if (pads === undefined) {
    const hour = new Intl.DateTimeFormat(locale, { timeStyle: "short" })
      .formatToParts(new Date(2000, 0, 1, 1, 30))
      .find((part) => part.type === "hour")?.value;
    // Count code points: digits outside the BMP (e.g. "-u-nu-mathbold") are two UTF-16 units.
    pads = hour !== undefined && [...hour].length === 2;
    localePadsHourCache.set(key, pads);
  }
  return pads;
}

/**
 * Format a date plus clock time ("05/06/2026, 15:04:05"). Defaults mirror the
 * bare `toLocaleString()` this replaces: numeric date with seconds.
 */
export function formatDateTime(
  value: Date | string | number,
  options?: { dateStyle?: "numeric" | "medium"; seconds?: boolean },
): string {
  const date = toDate(value);
  if (!date) {
    return "";
  }
  const datePart = formatDate(date, options?.dateStyle ?? "numeric");
  const timePart = formatTime(date, (options?.seconds ?? true) ? { second: "2-digit" } : undefined);
  return `${datePart}, ${timePart}`;
}
