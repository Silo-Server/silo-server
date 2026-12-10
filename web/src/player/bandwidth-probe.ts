import { v2 } from "@/api/v2/request";
import { queryClient } from "@/lib/query-client";
import { DEFAULT_PROBE_URL, measureBandwidth, ProbeRateLimited } from "./bandwidth-measure";
import {
  cancelBandwidthProbe,
  configureMediaActivityHooks,
  inPlaybackStartQuietPeriod,
  installMediaTracking,
  lockManager,
  mediaActiveHere,
  mediaActiveInAnyTab,
  mediaElementReleased,
  playbackStartEnded,
  resetMediaActivityOnStop,
  resetPlayingHoldForTests,
  sourceLoadStarted,
} from "./bandwidth-media-activity";
import {
  handheldOnUnknownLink,
  onMeteredConnection,
  playbackNetworkTier,
  probeTransport,
  type PlaybackNetworkTier,
} from "./bandwidth-network";
import {
  dropOutgrownSettledProbe,
  forgetServerReadings,
  keepOwnResult,
  keepServerReadings,
  keptReadingCurrent,
  recoveryThresholdKbps,
  resetPageReadings,
  withinProbeBounds,
} from "./bandwidth-readings";
import {
  currentNetwork,
  networkInformation,
  type NetworkInformationLike,
} from "./network-information";
import type { ProbeMode, ProbeResult } from "./probe-meter";
import { seedPlaybackCapabilitiesV2 } from "./start-v2";
import { preconnectToStreamOrigin } from "./stream-url";

/**
 * The connection speed test (docs/design/2026-10-17-buffering-quality.md,
 * Connection speed test), for `bandwidth_estimate_kbps`.
 *
 * Browsers will not tell us: Chromium caps `navigator.connection.downlink` at
 * 10 Mbps and Safari and Firefox have no such API, while Auto quality needs to
 * know whether a viewer can sustain a 4K source at 60–100 Mbps. So the app
 * times random bytes from the server, on one connection as playback uses.
 *
 * The server keeps the reading for this device on the connection it is using
 * now. The app reads it at once on sign-in, when a hidden tab is shown again,
 * after a new connection type and when the browser is back online, so an early
 * playback start already sends it, and runs the quick test a few seconds later
 * only when no reading proves the link. The current readings are kept
 * (bandwidth-readings.ts) so playback starts can read them at once.
 */

export { forgetBandwidthEstimate, readMeasuredBandwidthKbps } from "./bandwidth-readings";
export { ProbeRateLimited } from "./bandwidth-measure";
export { networkInformation } from "./network-information";
export { onMeteredConnection, playbackNetworkTier, type PlaybackNetworkTier };
export { cancelBandwidthProbe, mediaElementReleased, playbackStartEnded, sourceLoadStarted };

/** Let the first screen settle before spending bandwidth on a test. */
const TEST_DELAY_MS = 5_000;
/**
 * A tab shown again this soon is still on the network it left, so it does
 * not read again. Matches HIDDEN_EVENTS_SOCKET_GRACE_MS, so a short tab
 * switch sends nothing anywhere in the app.
 */
const SHORT_ABSENCE_MS = 60_000;
/** How long a reading lasts when the server does not say. */
const DEFAULT_READING_MAX_AGE_MS = 7 * 24 * 60 * 60 * 1000;
/** The query Settings reads the connection with; the schedule keeps it current. */
export const CONNECTION_QUERY_KEY = ["playback", "connection"] as const;

/**
 * Bumped on a network change and when the schedule stops: a server read still
 * in flight then describes another network or account, and is dropped.
 */
let readingEpoch = 0;

/**
 * Identifies the connection generation and network on which a playback plan
 * started measuring, so recovery headroom never invalidates another network's
 * kept readings.
 */
export interface ConnectionSource {
  readingEpoch: number;
  network: string;
  planId?: string;
}

/** Captures the active connection/network identity for a newly adopted plan. */
export function currentConnectionSource(planId?: string): ConnectionSource {
  return { readingEpoch, network: currentNetwork(), planId };
}

/** Reports whether `source` still matches the active connection and network. */
export function matchesConnectionSource(source: ConnectionSource): boolean {
  return source.readingEpoch === readingEpoch && source.network === currentNetwork();
}

/**
 * Connection-scoped suppression of a settled probe outgrown by clean playback
 * recovery, so an immediate playback-exit `GET /connection` racing ahead of
 * `plan_summary` cannot restore the stale slow probe.
 */
interface RecoveredProbeGuard {
  readingEpoch: number;
  network: string;
  cutoffMs: number;
  headroomKbps: number;
}

let recoveredProbeGuard: RecoveredProbeGuard | undefined;

/** The test ran but the server did not keep its result. */
export class ProbeNotSaved extends Error {
  constructor() {
    super("The speed test result could not be saved");
  }
}

/** The capability fields the test reads. */
interface ProbeSchedule {
  url: string;
  targetKbps?: number;
  automatic: boolean;
  maxAgeMs: number;
  /** connection_speed_v1: results are reported and the server keeps the reading. */
  reporting: boolean;
}

async function probeSchedule(): Promise<ProbeSchedule> {
  const cap = await v2("GET /api/v2/playback/capabilities");
  seedPlaybackCapabilitiesV2({ apiBaseUrl: "/api/v2" }, cap);
  if (cap.bandwidth_probe_url) {
    preconnectToStreamOrigin(cap.bandwidth_probe_url);
  }
  const reporting = cap.features.includes("connection_speed_v1") && !!cap.bandwidth_probe_url;
  if (!reporting) {
    return {
      url: DEFAULT_PROBE_URL,
      automatic: true,
      maxAgeMs: DEFAULT_READING_MAX_AGE_MS,
      reporting,
    };
  }
  return {
    url: cap.bandwidth_probe_url!,
    targetKbps: cap.bandwidth_probe_target_kbps,
    automatic: cap.bandwidth_probe_automatic !== false,
    maxAgeMs: (cap.bandwidth_probe_max_age_seconds ?? 0) * 1000 || DEFAULT_READING_MAX_AGE_MS,
    reporting,
  };
}

/** A probe or playback sample the server keeps; a sample is always a lower bound. */
interface ServerReading {
  kbps: number;
  lowerBound: boolean;
  measuredAt: number;
}

interface ServerReadingCheck {
  provesLink: boolean;
  retestAfterMs?: number;
}

/**
 * Reads what the server keeps for this connection, keeps every current reading
 * for playback starts, shares the read with Settings, and says whether one
 * proves the link: a settled rate, or a lower bound at least the current
 * target.
 */
async function readServerReading(schedule: ProbeSchedule): Promise<ServerReadingCheck> {
  const epoch = readingEpoch;
  const network = currentNetwork();
  const connection = await v2("GET /api/v2/playback/connection");
  if (epoch !== readingEpoch || network !== currentNetwork()) {
    throw new Error("The connection changed during the read");
  }
  queryClient.setQueryData(CONNECTION_QUERY_KEY, connection);
  const guard =
    recoveredProbeGuard &&
    recoveredProbeGuard.readingEpoch === epoch &&
    recoveredProbeGuard.network === network
      ? recoveredProbeGuard
      : undefined;
  const readings: ServerReading[] = [];
  let probeSuppressed = false;
  if (connection.probe) {
    const measuredAt = Date.parse(connection.probe.measured_at);
    const suppressedByRecovery =
      guard !== undefined &&
      !connection.probe.lower_bound &&
      measuredAt <= guard.cutoffMs &&
      guard.headroomKbps >= recoveryThresholdKbps(connection.probe.kbps);
    if (suppressedByRecovery) {
      probeSuppressed = true;
    } else {
      readings.push({
        kbps: connection.probe.kbps,
        lowerBound: connection.probe.lower_bound,
        measuredAt,
      });
    }
  }
  const limitSuppressed =
    guard !== undefined &&
    connection.learned_limit != null &&
    Date.parse(connection.learned_limit.observed_at) <= guard.cutoffMs &&
    guard.headroomKbps >= recoveryThresholdKbps(connection.learned_limit.kbps);
  if (guard && !probeSuppressed && !limitSuppressed) {
    // The server already reflects recovery or a newer observation.
    recoveredProbeGuard = undefined;
  }
  if (connection.playback_sample)
    readings.push({
      kbps: connection.playback_sample.kbps,
      lowerBound: true,
      measuredAt: Date.parse(connection.playback_sample.measured_at),
    });
  const now = Date.now();
  const current = readings.filter(
    (reading) => withinProbeBounds(reading.kbps) && now - reading.measuredAt <= schedule.maxAgeMs,
  );
  // The server's clock dates the reading; one behind this device's must not
  // read as from the future and be dropped.
  keepServerReadings(
    current.map((reading) => ({
      kbps: reading.kbps,
      measuredAt: Math.min(reading.measuredAt, now),
      maxAgeMs: schedule.maxAgeMs,
      lowerBound: reading.lowerBound,
    })),
  );
  const activeLimit = connection.learned_limit != null && !limitSuppressed;
  const rawRetestAfterMs = connection.retest_after
    ? Date.parse(connection.retest_after)
    : Number.NaN;
  const retestAfterMs =
    (probeSuppressed || limitSuppressed) && !activeLimit ? Number.NaN : rawRetestAfterMs;
  constrainedConnection = activeLimit || Number.isFinite(retestAfterMs);
  // Two-way retest_after: before the deadline, do not re-probe early; once
  // reached, treat the connection as due for an automatic recovery quick probe.
  if (Number.isFinite(retestAfterMs)) {
    return { provesLink: now < retestAfterMs, retestAfterMs };
  }
  // Without a target the server has nothing to measure against, and a failed
  // target lookup must not send every client into a test.
  return {
    provesLink: current.some(
      (reading) =>
        !reading.lowerBound ||
        schedule.targetKbps === undefined ||
        reading.kbps >= schedule.targetKbps,
    ),
  };
}

/**
 * Runs one test and keeps what it measured: on the server, and here for starts.
 * Rejects with ProbeNotSaved when the server did not take the result.
 */
async function collectProbe(
  signal: AbortSignal,
  mode: ProbeMode,
  schedule: ProbeSchedule,
): Promise<ProbeResult | undefined> {
  const result = await measureBandwidth(signal, mode, schedule.targetKbps, schedule.url);
  if (!result || signal.aborted) return undefined;
  if (!schedule.reporting) {
    recoveredProbeGuard = undefined;
    keepOwnResult(result.kbps, schedule.maxAgeMs);
    return result;
  }
  try {
    // Only Test speed runs the accurate test. The viewer asked for it, so a
    // result above the learned limit lifts the limit, as Reset would.
    await v2("POST /api/v2/playback/bandwidth-probe/results", {
      body: {
        ...result,
        transport: probeTransport(),
        ...(mode === "accurate" ? { manual: true } : {}),
      },
      signal,
    });
  } catch {
    throw new ProbeNotSaved();
  }
  recoveredProbeGuard = undefined;
  // The server kept the result; if reading it back fails, the next look does.
  // Test speed's result replaced the server's playback sample, so until then
  // starts send nothing rather than an older, higher kept sample; the server
  // plans with its own reading.
  const check = await readServerReading(schedule).catch(() => {
    if (mode === "accurate") forgetServerReadings();
    return undefined;
  });
  if (check) {
    syncRetestWakeup?.(schedule, check.retestAfterMs);
  }
  return result;
}

/**
 * Why a running test was stopped: media began playing or starting, the tab was
 * hidden, the link became metered, the network changed, the schedule stopped,
 * or Test speed replaced an automatic test.
 */
type ProbeStop = "playback" | "hidden" | "metered" | "network" | "stopped" | "replaced";

/** The test measuring now, automatic or Test speed. */
let activeProbe: AbortController | undefined;
/** The automatic test from its planned start until its lock is released. */
let automaticRun: Promise<void> | undefined;
/** The Test speed in progress, which a second tap joins. */
let speedTest: Promise<ProbeResult | SpeedTestSkipped> | undefined;

function stopProbe(reason: ProbeStop): void {
  activeProbe?.abort(reason);
}

/** Whether a test is measuring and has not been stopped. */
function probeRunning(): boolean {
  return activeProbe !== undefined && !activeProbe.signal.aborted;
}

function stopReason(signal: AbortSignal): ProbeStop | undefined {
  return signal.aborted ? (signal.reason as ProbeStop) : undefined;
}

/**
 * Why Test speed did not run or measure: media is playing or starting, the
 * link is metered (Settings shows the metered note instead), or another tab
 * is testing.
 */
export type SpeedTestSkipped = "playing" | "metered" | "busy";

/** What a stopped Test speed tells the viewer; other stops measured nothing. */
function speedTestStopped(signal: AbortSignal): SpeedTestSkipped {
  const reason = stopReason(signal);
  if (reason === "playback") return "playing";
  if (reason === "metered") return "metered";
  throw new Error("The connection speed could not be measured");
}

/**
 * Settings → Test speed: runs the accurate test now, whenever no media plays
 * or loads. It replaces a running automatic test, and a second call joins the
 * one in progress. Resolves to what it measured, or to why it could not run.
 * Rejects when it ran and measured nothing, with ProbeRateLimited for a 429
 * and ProbeNotSaved when the server refused the result.
 */
export function testConnectionSpeed(): Promise<ProbeResult | SpeedTestSkipped> {
  speedTest ??= runSpeedTest().finally(() => {
    speedTest = undefined;
  });
  return speedTest;
}

async function runSpeedTest(): Promise<ProbeResult | SpeedTestSkipped> {
  if (onMeteredConnection()) return "metered";
  if (mediaActiveHere()) return "playing";
  const replaced = automaticRun;
  if (replaced) {
    // The automatic test would only split the link with this one.
    cancelEpoch++;
    stopProbe("replaced");
  }
  // Registered before waiting for the replaced test to end, so what stops a
  // test meanwhile (a hide, metering, a new network, playback) stops this one.
  const probe = new AbortController();
  const { signal } = probe;
  activeProbe = probe;
  const run = async (): Promise<ProbeResult | SpeedTestSkipped> => {
    if (signal.aborted) return speedTestStopped(signal);
    const locks = lockManager();
    if (locks && (await mediaActiveInAnyTab(locks))) return "playing";
    let result: ProbeResult | undefined;
    try {
      result = await collectProbe(signal, "accurate", await probeSchedule());
    } catch (error) {
      // Playback that starts mid-test cancels it; that is not a failed measurement.
      if (signal.aborted) return speedTestStopped(signal);
      if (error instanceof ProbeRateLimited) holdAutomaticTests(error.retryAfter);
      throw error;
    }
    if (result) return result;
    if (signal.aborted) return speedTestStopped(signal);
    throw new Error("The connection speed could not be measured");
  };
  try {
    if (replaced) await replaced.catch(() => undefined);
    const locks = lockManager();
    return locks
      ? await locks.request(PROBE_LOCK_NAME, { ifAvailable: true }, (lock) =>
          lock ? run() : "busy",
        )
      : await run();
  } finally {
    if (activeProbe === probe) activeProbe = undefined;
  }
}

let scheduleCleanup: (() => void) | undefined;
/** Whether the active connection has a learned limit or pending retest_after. */
let constrainedConnection = false;
/** Triggers a background connection check when a constrained playback ends. */
let triggerIdleLook: (() => void) | undefined;
/** Arms or clears the active schedule's recovery wakeup after a probe saves. */
let syncRetestWakeup: ((schedule: ProbeSchedule, retestAfterMs?: number) => void) | undefined;

/** Marks the active connection constrained (e.g. a plan carrying bandwidth_limit). */
export function noteConstrainedPlayback(): void {
  constrainedConnection = true;
}

/**
 * Drops a stale local settled probe outgrown by clean post-stall playback
 * headroom for `source`, and guards against a racing playback-exit connection
 * read restoring that probe before `plan_summary` commits on the server.
 */
export function notePlaybackRecovery(
  headroomKbps: number,
  cleanPlayedMs: number,
  source: ConnectionSource,
): void {
  if (!withinProbeBounds(headroomKbps) || cleanPlayedMs < 120_000) return;
  if (!matchesConnectionSource(source)) return;
  const now = Date.now();
  recoveredProbeGuard = {
    readingEpoch: source.readingEpoch,
    network: source.network,
    cutoffMs: now - cleanPlayedMs,
    headroomKbps,
  };
  dropOutgrownSettledProbe(headroomKbps, cleanPlayedMs, source.network, now);
}

/**
 * Bumped by cancelBandwidthProbe and when Test speed takes over, so a test
 * still waiting for the cross-tab lock does not begin once the lock arrives.
 */
let cancelEpoch = 0;
/**
 * A 429's Retry-After: no automatic test before then. It holds across profile
 * and account changes for as long as the page runs.
 */
let notBefore = 0;
/** Web Lock that lets one tab at a time run a test. */
const PROBE_LOCK_NAME = "silo-bandwidth-probe";

configureMediaActivityHooks({
  onPlaybackStarted: () => {
    cancelEpoch++;
    stopProbe("playback");
  },
  onPlayingDetected: () => {
    stopProbe("playback");
  },
  onMediaIdleReleased: () => {
    if (constrainedConnection) triggerIdleLook?.();
  },
});

function holdAutomaticTests(retryAfterSeconds: number): void {
  notBefore = Math.max(notBefore, Date.now() + retryAfterSeconds * 1000);
}

function tabHidden(): boolean {
  return typeof document !== "undefined" && document.visibilityState === "hidden";
}

/** Whether nothing about the link or the media stops an automatic test now. */
function automaticTestAllowed(): boolean {
  return (
    !onMeteredConnection() &&
    !handheldOnUnknownLink() &&
    !mediaActiveHere() &&
    !inPlaybackStartQuietPeriod()
  );
}

/**
 * Keeps a current reading while the app is signed in: reads the server's at
 * once on sign-in, when a tab hidden for a minute or more is shown again,
 * after the browser reports a new connection type and when it is back online,
 * and runs the quick test `testDelayMs` later only when none proves the link.
 * A tab back from a shorter switch sends nothing unless the hide stopped a
 * test it owed or a recovery wakeup deadline is pending. A hidden tab neither
 * reads nor tests. Returns a function that stops the schedule.
 */
export function scheduleBandwidthProbe(testDelayMs = TEST_DELAY_MS): () => void {
  stopBandwidthProbes();
  try {
    installMediaTracking();
  } catch {
    // Cross-tab coordination is optional.
  }
  // Set when the schedule stops, so it never looks again.
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let pendingRetestTimer = false;
  let pendingRetestAfterMs: number | undefined;
  const clearScheduledTimer = () => {
    clearTimeout(timer);
    timer = undefined;
    pendingRetestTimer = false;
  };
  const later = (ms: number, step: () => Promise<void>, isRetest = false) => {
    if (stopped) return;
    clearTimeout(timer);
    pendingRetestTimer = isRetest;
    timer = setTimeout(
      () => {
        timer = undefined;
        pendingRetestTimer = false;
        void step();
      },
      Math.min(Math.max(0, ms), 2_147_483_647),
    );
  };
  /** Whether nothing stops an automatic test from running now. */
  const testMayRun = () =>
    !probeRunning() &&
    !speedTest &&
    !tabHidden() &&
    !stopped &&
    automaticTestAllowed() &&
    Date.now() >= notBefore;
  const readingProvesLink = (schedule: ProbeSchedule): Promise<ServerReadingCheck> =>
    schedule.reporting
      ? readServerReading(schedule)
      : Promise.resolve({ provesLink: keptReadingCurrent() });
  const runRetestLook = async () => {
    pendingRetestAfterMs = undefined;
    if (!mediaActiveHere()) await look();
  };
  const scheduleRetestWakeup = (schedule: ProbeSchedule, retestAfterMs?: number) => {
    if (!schedule.automatic || retestAfterMs === undefined) {
      pendingRetestAfterMs = undefined;
      if (pendingRetestTimer) clearScheduledTimer();
      return;
    }
    pendingRetestAfterMs = retestAfterMs;
    if (tabHidden() || stopped) return;
    const delay = retestAfterMs - Date.now();
    if (delay <= 0) return;
    later(delay, runRetestLook, true);
  };
  // Until a look starts on this network, even a quick tab switch reads.
  let lookDue = true;
  // A look found nothing proving the link, and no test has reached an answer
  // since: the hide stopped it, or the tab was hidden before it ran.
  let owedTest: ProbeSchedule | undefined;
  let hiddenAt: number | undefined;
  /** A test skipped or refused for anything but a hide is not owed. */
  const skipTest = () => {
    if (!tabHidden()) owedTest = undefined;
  };
  // The test is best effort too: one that fails waits for the next look. A
  // test resumed after a short absence does not read again first.
  const planTest = (schedule: ProbeSchedule, readFirst = true) =>
    later(testDelayMs, () => testUnderLock(schedule, readFirst).catch(() => undefined));
  const look = async () => {
    // A test already running keeps what it measures when it settles; one that
    // was stopped, as by a network change, measures nothing.
    if (probeRunning() || tabHidden() || stopped) return;
    lookDue = false;
    owedTest = undefined;
    pendingRetestAfterMs = undefined;
    try {
      const schedule = await probeSchedule();
      const check = await readingProvesLink(schedule);
      if (check.provesLink) {
        scheduleRetestWakeup(schedule, check.retestAfterMs);
        return;
      }
      if (!schedule.automatic) return;
      owedTest = schedule;
      if (testMayRun()) planTest(schedule);
      else skipTest();
    } catch {
      // Best effort: a failed read changes nothing kept here, and the next
      // look tries again.
    }
  };
  const testUnderLock = (schedule: ProbeSchedule, readFirst: boolean) => {
    if (!testMayRun()) {
      skipTest();
      return Promise.resolve();
    }
    // Tabs share the reading, so only one of them tests at a time: two tests
    // at once would split the link and both read low.
    const epoch = cancelEpoch;
    const test = async () => {
      if (epoch !== cancelEpoch || !testMayRun()) return skipTest();
      const locks = lockManager();
      // Another tab may be playing; this tab's own check cannot see it.
      if (locks && (await mediaActiveInAnyTab(locks))) return skipTest();
      if (epoch !== cancelEpoch || !testMayRun()) return skipTest();
      const probe = new AbortController();
      activeProbe = probe;
      try {
        // Another tab, or another device, may have tested meanwhile.
        if (readFirst) {
          const check = await readingProvesLink(schedule);
          if (check.provesLink) {
            scheduleRetestWakeup(schedule, check.retestAfterMs);
            return;
          }
        }
        if (probe.signal.aborted) return;
        await collectProbe(probe.signal, "quick", schedule);
      } catch (error) {
        if (error instanceof ProbeRateLimited) holdAutomaticTests(error.retryAfter);
      } finally {
        if (activeProbe === probe) activeProbe = undefined;
        // Only a hide leaves the test owed for the tab's return.
        if (stopReason(probe.signal) !== "hidden") owedTest = undefined;
      }
    };
    const locks = lockManager();
    const run = locks
      ? // Another tab holding the lock is testing and will share its reading.
        locks
          .request(PROBE_LOCK_NAME, { ifAvailable: true }, (lock) => (lock ? test() : skipTest()))
          .then(() => undefined)
      : test();
    automaticRun = run;
    return run.finally(() => {
      if (automaticRun === run) automaticRun = undefined;
    });
  };
  // A new network means a different reading on the server; the browser also
  // fires `change` when only its own downlink or RTT estimate moves, which is
  // not a new network.
  const network = networkInformation() as (NetworkInformationLike & EventTarget) | undefined;
  let networkType = network?.type;
  let metered = onMeteredConnection();
  const networkChanged = () => {
    cancelEpoch++;
    readingEpoch++;
    recoveredProbeGuard = undefined;
    constrainedConnection = false;
    pendingRetestAfterMs = undefined;
    clearScheduledTimer();
    stopProbe("network");
    forgetServerReadings();
    // A Settings read still out describes the network left. Invalidating
    // alone would join a first read rather than replace it.
    void queryClient.cancelQueries({ queryKey: CONNECTION_QUERY_KEY });
    void queryClient.invalidateQueries({ queryKey: CONNECTION_QUERY_KEY });
    lookDue = true;
    later(0, look);
  };
  const onNetworkChange = () => {
    // Data Saver can turn on or off without a new link type; that changes the
    // metering, which counts as a new network too.
    const nowMetered = onMeteredConnection();
    if (nowMetered) stopProbe("metered");
    if (network?.type === networkType && nowMetered === metered) return;
    networkType = network?.type;
    metered = nowMetered;
    networkChanged();
  };
  const onVisibility = () => {
    if (tabHidden()) {
      hiddenAt = Date.now();
      // A hidden tab does not test; one that is running stops and measured nothing.
      // Preserve pendingRetestAfterMs so a brief tab switch rearms the wakeup.
      clearScheduledTimer();
      cancelEpoch++;
      stopProbe("hidden");
      return;
    }
    const shortAbsence = hiddenAt !== undefined && Date.now() - hiddenAt < SHORT_ABSENCE_MS;
    hiddenAt = undefined;
    if (lookDue || !shortAbsence) {
      later(0, look);
    } else if (owedTest) {
      planTest(owedTest, false);
    } else if (pendingRetestAfterMs !== undefined) {
      const remaining = pendingRetestAfterMs - Date.now();
      if (remaining <= 0) {
        later(0, runRetestLook);
      } else {
        later(remaining, runRetestLook, true);
      }
    }
  };
  network?.addEventListener?.("change", onNetworkChange);
  document.addEventListener("visibilitychange", onVisibility);
  // A browser that cannot report network changes still says when it is back
  // online, which may be on another network.
  window.addEventListener("online", networkChanged);
  syncRetestWakeup = scheduleRetestWakeup;
  triggerIdleLook = () => {
    if (!tabHidden() && !stopped && !mediaActiveHere()) later(0, look);
  };
  scheduleCleanup = () => {
    stopped = true;
    syncRetestWakeup = undefined;
    triggerIdleLook = undefined;
    constrainedConnection = false;
    pendingRetestAfterMs = undefined;
    clearScheduledTimer();
    network?.removeEventListener?.("change", onNetworkChange);
    document.removeEventListener("visibilitychange", onVisibility);
    window.removeEventListener("online", networkChanged);
  };
  if (!tabHidden()) later(0, look);
  return stopBandwidthProbes;
}

/**
 * Stops the schedule and any running test, e.g. on sign-out or a profile
 * switch. The next schedule reads the server before starts send its reading
 * again. A 429's hold stays, since it is the server's.
 */
export function stopBandwidthProbes(): void {
  scheduleCleanup?.();
  scheduleCleanup = undefined;
  readingEpoch++;
  recoveredProbeGuard = undefined;
  resetPageReadings();
  resetMediaActivityOnStop();
  stopProbe("stopped");
}

/** Clears the schedule, media hold and 429 hold so each test starts clean. */
export function resetBandwidthProbesForTests(): void {
  stopBandwidthProbes();
  resetPlayingHoldForTests();
  notBefore = 0;
}
