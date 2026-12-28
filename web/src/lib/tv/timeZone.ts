import { cachedFormat, preferredDateLocale } from "@/lib/datetime";

/** Every zone this browser can name, for the viewer to pick from. */
export function timeZoneChoices(): string[] {
  const zones =
    typeof Intl.supportedValuesOf === "function" ? Intl.supportedValuesOf("timeZone") : [];
  return zones.includes("UTC") ? zones : ["UTC", ...zones];
}

/** What `locale` calls a zone, in the style asked; null where the browser does not know the zone. */
function zoneNamePart(
  zone: string,
  atMs: number,
  style: "longGeneric" | "long" | "short",
  locale = preferredDateLocale(),
): string | null {
  try {
    const part = cachedFormat(locale, { timeZone: zone, timeZoneName: style })
      .formatToParts(atMs)
      .find((candidate) => candidate.type === "timeZoneName")?.value;
    return part || null;
  } catch {
    return null;
  }
}

// "GMT+05:45": what Intl gives a zone it has no name for in the asked style.
const OFFSET_NAME = /^(GMT|UTC)(?:[+\u2212-]|$)/;

/**
 * A zone as people call it: "Central European Time", not `Europe/Berlin`.
 * Where the language has no generic name for the zone, the name in force at
 * `atMs` stands in ("Coordinated Universal Time", "Central European Summer
 * Time"), and where it has none at all, the city with its offset.
 */
export function timeZoneName(zone: string, atMs: number): string {
  const generic = zoneNamePart(zone, atMs, "longGeneric");
  if (generic && !OFFSET_NAME.test(generic)) return generic;
  const specific = zoneNamePart(zone, atMs, "long");
  if (specific && !OFFSET_NAME.test(specific)) return specific;
  const offset = specific ?? generic;
  if (!offset) return zone;
  // Punctuation around an offset, not words to translate.
  return zone.includes("/") ? `${timeZoneCity(zone)} (${offset})` : offset;
}

/**
 * A zone in a few letters, for a label with little room: "CET", "PST", or the
 * offset ("GMT+5:30") where the language has no abbreviation for it.
 */
export function timeZoneAbbreviation(zone: string, atMs: number): string {
  const own = zoneNamePart(zone, atMs, "short");
  if (own && !OFFSET_NAME.test(own)) return own;
  // A language abbreviates the zones of its own region only. The English
  // abbreviations are the ones in use everywhere, so they stand in.
  for (const locale of ABBREVIATION_LOCALES) {
    const part = zoneNamePart(zone, atMs, "short", locale);
    if (part && !OFFSET_NAME.test(part)) return part;
  }
  return own ?? zone;
}

const ABBREVIATION_LOCALES = ["en-US", "en-GB", "en-AU", "en-IN"];

/** The city part of a zone id, for telling apart zones that share a name. */
export function timeZoneCity(zone: string): string {
  return (zone.split("/").at(-1) ?? zone).replaceAll("_", " ");
}

/** A zone in the picker: the city that identifies it, then its name. */
export function timeZoneChoiceLabel(zone: string, atMs: number): string {
  const name = timeZoneName(zone, atMs);
  const city = timeZoneCity(zone);
  // Punctuation between a city and its zone's name, not words to translate.
  return name.startsWith(city) ? name : `${city} · ${name}`;
}

/** The calendar day `ms` falls on in `zone`, as a value to compare. */
export function dayKey(ms: number, zone: string): string {
  return cachedFormat("en-CA", {
    timeZone: zone,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).format(ms);
}

/** The day `ms` falls on in `zone`, to read: "Thursday, December 3". */
export function formatGuideDay(ms: number, zone: string, style: "long" | "short" = "long"): string {
  return cachedFormat(preferredDateLocale(), {
    timeZone: zone,
    weekday: style,
    month: style,
    day: "numeric",
  }).format(ms);
}

const QUARTER_HOUR_MS = 15 * 60 * 1000;

/**
 * The instants in `[startMs, endMs)` where a new day starts in `zone`. Zone
 * offsets are whole quarter hours, so midnight is found on one.
 */
export function midnightsWithin(startMs: number, endMs: number, zone: string): number[] {
  const result: number[] = [];
  let ms = Math.ceil(startMs / QUARTER_HOUR_MS) * QUARTER_HOUR_MS;
  let previous = dayKey(ms - QUARTER_HOUR_MS, zone);
  for (; ms < endMs; ms += QUARTER_HOUR_MS) {
    const key = dayKey(ms, zone);
    if (key !== previous && ms > startMs) result.push(ms);
    previous = key;
  }
  return result;
}

/** The minute of the hour `ms` falls on in `zone`. */
function minuteOfHour(ms: number, zone: string): number {
  const part = cachedFormat("en-US", { timeZone: zone, minute: "numeric" })
    .formatToParts(ms)
    .find((candidate) => candidate.type === "minute")?.value;
  return Number(part ?? 0);
}

/**
 * The first instant after `ms` that is on the hour in `zone`. Zone offsets
 * are whole quarter hours, so it is found on one. It is looked for over two
 * hours: a clock change can skip an hour's start (a zone that moves by half
 * an hour skips from 2:00 to 2:30).
 */
export function nextHourStart(ms: number, zone: string): number {
  let at = (Math.floor(ms / QUARTER_HOUR_MS) + 1) * QUARTER_HOUR_MS;
  for (let step = 0; step < 8 && minuteOfHour(at, zone) !== 0; step++) at += QUARTER_HOUR_MS;
  return at;
}
