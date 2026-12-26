import { storage } from "@/utils/storage";
import { MIN_HEADROOM_CLEAN_PLAYED_MS } from "./media-data-meter";
import { currentNetwork } from "./network-information";
import { MAX_PROBE_KBPS, MIN_PROBE_KBPS } from "./probe-meter";

/**
 * The connection speed readings the app keeps for playback starts: the
 * server's, after this page has read them, and results this device measured
 * against a server that keeps nothing. The speed test schedule
 * (bandwidth-probe.ts) keeps them current.
 */

/** A reading kept for playback starts. */
export interface KeptReading {
  kbps: number;
  measuredAt: number;
  maxAgeMs: number;
  /** Only server readings have a source. Device measurements are always probes. */
  source?: "probe" | "playback_sample";
  /** True for a lower-bound quick probe or playback sample; false/absent for a settled probe. */
  lowerBound?: boolean;
  /**
   * The connection type a result this device measured itself was taken on,
   * against a server without connection_speed_v1. A server's reading has none:
   * it is for the connection the server saw.
   */
  network?: string;
}

/** Keep both readings so a probe still counts when a higher sample expires. */
interface StoredEntry {
  readings: KeptReading[];
  writtenAt: number;
}

/**
 * The entry this page last wrote. localStorage can be full or unavailable,
 * and its writes then fail silently; this copy keeps the reading in effect
 * for this page anyway.
 */
let pageEntry: string | undefined;
/**
 * Whether this page has read the server since its schedule started. Until it
 * has, a server's reading in storage may be the last session's, taken on
 * another network or for another account, so starts do not send it.
 */
let serverReadingConfirmed = false;

/** Whether `kbps` is a rate a start may send: within the probe's bounds. */
export function withinProbeBounds(kbps: number): boolean {
  return kbps >= MIN_PROBE_KBPS && kbps <= MAX_PROBE_KBPS;
}

function parseStored(raw: string | null | undefined): StoredEntry | undefined {
  if (!raw) return undefined;
  try {
    const parsed = JSON.parse(raw) as Partial<StoredEntry>;
    // An entry an older build wrote has no reading list; the next look replaces it.
    if (!Array.isArray(parsed.readings) || typeof parsed.writtenAt !== "number") return undefined;
    const readings = parsed.readings.filter(
      (reading): reading is KeptReading =>
        typeof reading?.kbps === "number" &&
        typeof reading.measuredAt === "number" &&
        typeof reading.maxAgeMs === "number" &&
        (reading.source === undefined ||
          reading.source === "probe" ||
          reading.source === "playback_sample") &&
        (reading.lowerBound === undefined || typeof reading.lowerBound === "boolean") &&
        (reading.network === undefined || typeof reading.network === "string"),
    );
    return { readings, writtenAt: parsed.writtenAt };
  } catch {
    return undefined;
  }
}

/** The newer of this page's entry and the shared one another tab may have written. */
function readStored(): StoredEntry | undefined {
  const page = parseStored(pageEntry);
  const shared = parseStored(storage.get(storage.KEYS.BANDWIDTH_ESTIMATE));
  if (!page) return shared;
  if (!shared) return page;
  return shared.writtenAt > page.writtenAt ? shared : page;
}

function writeStored(readings: KeptReading[]): void {
  pageEntry = JSON.stringify({ readings, writtenAt: Date.now() } satisfies StoredEntry);
  storage.set(storage.KEYS.BANDWIDTH_ESTIMATE, pageEntry);
}

/**
 * Check for a current probe at start time. It can expire while the page is
 * open, leaving only a sample. Older tabs can also write server readings
 * without a source, which cannot establish that a probe exists.
 */
function bestKeptKbps(
  readings: readonly KeptReading[],
  now: number,
  include: (reading: KeptReading) => boolean = () => true,
): number | undefined {
  const network = currentNetwork();
  let best: number | undefined;
  let hasProbe = false;
  for (const reading of readings) {
    if (reading.measuredAt > now || now - reading.measuredAt > reading.maxAgeMs) continue;
    if (!withinProbeBounds(reading.kbps) || !include(reading)) continue;
    if (reading.network !== undefined && reading.network !== network) continue;
    if (reading.network !== undefined || reading.source === "probe") hasProbe = true;
    if (best === undefined || reading.kbps > best) best = reading.kbps;
  }
  return hasProbe ? best : undefined;
}

/** Drops the kept readings, in this page and in localStorage. */
export function forgetBandwidthEstimate(): void {
  pageEntry = undefined;
  storage.remove(storage.KEYS.BANDWIDTH_ESTIMATE);
}

/**
 * Drops the server's readings, keeping results this device measured per
 * network, until this page reads the server again.
 */
export function forgetServerReadings(): void {
  const entry = readStored();
  const own = entry?.readings.filter((reading) => reading.network !== undefined) ?? [];
  if (own.length) writeStored(own);
  else forgetBandwidthEstimate();
  serverReadingConfirmed = false;
}

/** The current probe, raised by a higher current sample, for a playback start. */
export function readMeasuredBandwidthKbps(now = Date.now()): number | undefined {
  return bestKeptKbps(
    readStored()?.readings ?? [],
    now,
    (reading) => reading.network !== undefined || serverReadingConfirmed,
  );
}

/**
 * Keeps the server's current readings for this connection, or drops them when
 * there are none, and lets starts send them.
 */
export function keepServerReadings(readings: KeptReading[]): void {
  if (readings.length) writeStored(readings);
  else forgetBandwidthEstimate();
  serverReadingConfirmed = true;
}

/**
 * Forgets this page's copy of the readings until it reads the server again,
 * as when the schedule stops for a sign-out or a profile switch.
 */
export function resetPageReadings(): void {
  serverReadingConfirmed = false;
  pageEntry = undefined;
}

/** Keeps a result this device measured against a server that keeps nothing, per network. */
export function keepOwnResult(kbps: number, maxAgeMs: number): void {
  const network = currentNetwork();
  const others = (readStored()?.readings ?? []).filter(
    (reading) => reading.network !== undefined && reading.network !== network,
  );
  writeStored([...others, { kbps, measuredAt: Date.now(), maxAgeMs, network }]);
}

/** Minimum headroom rate required to outgrow a constraint at `kbps`: ceil(1.25 * kbps). */
function recoveryThresholdKbps(kbps: number): number {
  return Math.floor((kbps * 5 + 3) / 4);
}

/**
 * Mirrors the server's playback recovery (docs/playback-api.md) on the kept
 * readings, so the next start does not send a stale slow probe: each current
 * settled probe for `sourceNetwork`, or for the server's connection, that
 * predates the `cleanPlayedMs` interval ending `now`, is below `targetKbps`
 * when that is known, and is outgrown by `headroomKbps` (at least
 * recoveryThresholdKbps of it) becomes a lower bound of `headroomKbps`
 * measured `now`. Readings kept for other networks are untouched, and nothing
 * changes once the active network is no longer `sourceNetwork`.
 */
export function replaceOutgrownSettledProbe(
  headroomKbps: number,
  cleanPlayedMs: number,
  sourceNetwork: string,
  targetKbps: number | undefined,
  now = Date.now(),
): void {
  if (!withinProbeBounds(headroomKbps) || cleanPlayedMs < MIN_HEADROOM_CLEAN_PLAYED_MS) return;
  if (sourceNetwork !== currentNetwork()) return;
  const entry = readStored();
  if (!entry) return;
  const cutoff = now - cleanPlayedMs;
  let replaced = false;
  const readings = entry.readings.map((reading) => {
    if (
      (reading.network !== undefined && reading.network !== sourceNetwork) ||
      reading.lowerBound === true ||
      reading.measuredAt > cutoff ||
      now - reading.measuredAt > reading.maxAgeMs ||
      (targetKbps && reading.kbps >= targetKbps) ||
      headroomKbps < recoveryThresholdKbps(reading.kbps)
    )
      return reading;
    replaced = true;
    return { ...reading, kbps: headroomKbps, lowerBound: true, measuredAt: now };
  });
  if (replaced) writeStored(readings);
}

/** Whether a probe is current at `now` on a server without connection_speed_v1. */
export function keptReadingCurrent(now = Date.now()): boolean {
  return bestKeptKbps(readStored()?.readings ?? [], now) !== undefined;
}
