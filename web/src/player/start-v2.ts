/**
 * Starting playback on the native `/api/v2` contract.
 *
 * The flow is deliberately small: read capabilities (memoized per origin for
 * a minute), check the server offers protocol v3, POST the start with the
 * capabilities' `installation_id`, and retry while the failure looks
 * transient: the capabilities read, then the identical start body. Start is
 * idempotent server-side on `playback_attempt_id` plus the body digest, so a
 * retry after a lost reply returns the stored decision instead of a second
 * session. A 4xx is final: nothing is retained and the caller decides what
 * to do. A 500 gets a few quick retries instead of the whole budget.
 */

import { problemDisplayText } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";
import { t } from "@/i18n";
import { cancelBandwidthProbe } from "./bandwidth-probe";
import type { PlayerConfig } from "./context/PlayerConfigContext";
import {
  isTransientPlayerRequestError,
  playerFetchResponse,
  PlayerFetchError,
  retryAfterSecondsOf,
} from "./player-fetch";
import { playbackBaseUrl } from "./player-v2";
import {
  FEATURE_H264_8BIT_ONLY_V3,
  type DecisionResponseV3,
  type ReplanRequestV3,
  type StartRequestV3,
} from "./protocol-v3";
import { planSummariesSettled } from "./route-events-v2";
import { registerSessionMutations } from "./session-mutations";

export type PlaybackCapabilitiesV2 = components["schemas"]["PlaybackCapabilities"];

const CAPABILITIES_TTL_MS = 600_000;
const START_BUDGET_MS = 60_000;
// Covers the worker manifest readiness budget plus API transport overhead.
const START_TIMEOUT_MS = 45_000;
const CAPABILITIES_TIMEOUT_MS = 5_000;
// A 500 is usually a fault that stays, but the server also answers it while its
// database or a media drive is away for a moment. When every answer is a quick
// 500, the backoff below puts the sixth about 12.5 seconds after the first.
const START_MAX_SERVER_FAILURES = 6;

const capabilitiesCache = new Map<string, { at: number; cap: PlaybackCapabilitiesV2 }>();

/** Drops memoized capabilities; tests and a changed viewer call this. */
export function resetPlaybackCapabilitiesV2() {
  capabilitiesCache.clear();
}

/**
 * Seeds the capabilities cache from another caller (such as the post-boot
 * bandwidth probe scheduler) so the first playback start skips a redundant
 * `GET /api/v2/playback/capabilities` round-trip. The entry is keyed the way
 * playbackCapabilitiesV2 looks it up.
 */
export function seedPlaybackCapabilitiesV2(
  config: Pick<PlayerConfig, "apiBaseUrl" | "playbackBasePath">,
  cap: PlaybackCapabilitiesV2,
) {
  if (!Array.isArray(cap.features) || !Array.isArray(cap.protocol_versions)) return;
  capabilitiesCache.set(playbackBaseUrl(config), { at: Date.now(), cap });
}

/**
 * Reads `GET /api/v2/playback/capabilities`, memoized per playback base URL. A read
 * that times out or cannot reach the server answers with the last
 * capabilities this base URL returned, however old: a slow read must not fail
 * playback, and a start on a changed installation is refused with
 * `installation_changed`, which drops them.
 */
export async function playbackCapabilitiesV2(
  config: PlayerConfig,
  options: { force?: boolean } = {},
): Promise<PlaybackCapabilitiesV2> {
  const baseUrl = playbackBaseUrl(config);
  const cached = capabilitiesCache.get(baseUrl);
  if (!options.force && cached && Date.now() - cached.at < CAPABILITIES_TTL_MS) return cached.cap;
  try {
    const response = await playerFetchResponse(config, `${baseUrl}/capabilities`, {
      headers: { Accept: "application/json" },
      signal: AbortSignal.timeout(CAPABILITIES_TIMEOUT_MS),
    });
    if (response.status === 404) throw new Error(t("web.player.error.v2Unavailable"));
    if (!response.ok)
      throw new PlayerFetchError(response.status, t("web.player.error.capabilitiesUnavailable"));
    const cap = (await response.json()) as PlaybackCapabilitiesV2;
    if (!Array.isArray(cap.features) || !Array.isArray(cap.protocol_versions))
      throw new Error(t("web.player.error.capabilitiesInvalid"));
    capabilitiesCache.set(baseUrl, { at: Date.now(), cap });
    return cap;
  } catch (error) {
    if (cached && isTransientPlayerRequestError(error)) return cached.cap;
    throw error;
  }
}

function numericFileID(value: unknown): number {
  if (typeof value !== "string" || !/^[1-9]\d*$/.test(value))
    throw new Error("Invalid playback media file ID");
  const n = Number(value);
  if (!Number.isSafeInteger(n))
    throw new Error("Playback media file ID exceeds this player's supported range");
  return n;
}

/** Converts a v2 decision (string ids) into the player's v3 shape (numeric ids). */
export function decisionFromWireV2(
  wire: components["schemas"]["PlaybackDecision"],
): DecisionResponseV3 {
  const plan = wire.playback_plan;
  const converted = plan
    ? {
        ...plan,
        requested_media_file_id: numericFileID(plan.requested_media_file_id),
        effective_media_file_id: numericFileID(plan.effective_media_file_id),
        source: { ...plan.source, media_file_id: numericFileID(plan.source.media_file_id) },
      }
    : undefined;
  return { ...wire, playback_plan: converted } as DecisionResponseV3;
}

function pause(ms: number, signal?: AbortSignal): Promise<void> {
  signal?.throwIfAborted();
  return new Promise<void>((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal!.reason);
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

/**
 * Starts playback through `POST /api/v2/playback/start` and registers the
 * session for sequenced progress and stop. Throws PlayerFetchError for a
 * refused start (4xx, including `installation_changed`), repeated 500s, and
 * another 5xx that outlasts the retry budget; the network or timeout error
 * itself when no answer came within the budget; and a plain Error when
 * capabilities rule out v2 playback. The start goes out once the plan
 * summaries already sent are answered, for at most PLAN_SUMMARY_WAIT_MS, so
 * the server plans with the ending plan's recovery evidence.
 */
export async function startPlaybackV2(
  config: PlayerConfig,
  body: StartRequestV3,
  options: { signal?: AbortSignal } = {},
): Promise<DecisionResponseV3> {
  // A background bandwidth probe would compete with the media about to load.
  const endStart = cancelBandwidthProbe();
  // A start that fails or returns no plan loads no media, so speed tests need
  // not wait for it.
  try {
    await planSummariesSettled();
    const decision = await requestPlaybackStartV2(config, body, options);
    if (!decision.playback_plan) endStart();
    return decision;
  } catch (error) {
    endStart();
    throw error;
  }
}

async function requestPlaybackStartV2(
  config: PlayerConfig,
  body: StartRequestV3,
  options: { signal?: AbortSignal },
): Promise<DecisionResponseV3> {
  const url = `${playbackBaseUrl(config)}/start`;
  const deadline = Date.now() + START_BUDGET_MS;
  // Built once from the first capabilities read that succeeds, so every
  // retry sends the identical body.
  let start: { installationId: string; payload: string } | undefined;
  let serverFailures = 0;
  for (let attempt = 0; ; attempt++) {
    options.signal?.throwIfAborted();
    try {
      start ??= startBody(config, await playbackCapabilitiesV2(config), body);
      const { installationId, payload } = start;
      const controller = new AbortController();
      const timer = setTimeout(
        () => controller.abort(new DOMException("Playback start timed out", "TimeoutError")),
        Math.max(1, Math.min(START_TIMEOUT_MS, deadline - Date.now())),
      );
      const onAbort = () => controller.abort(options.signal?.reason);
      options.signal?.addEventListener("abort", onAbort, { once: true });
      let response: Response;
      try {
        response = await playerFetchResponse(config, url, {
          method: "POST",
          headers: { Accept: "application/json" },
          body: payload,
          signal: controller.signal,
        });
        // Keep cancellation active through body consumption. Losing a successful
        // body is an uncertain START and must retry the same attempt.
        const text = response.ok ? await response.text() : await response.text().catch(() => "");
        options.signal?.throwIfAborted();
        if (!response.ok) {
          let message = t("web.player.error.startRefused");
          let code: string | undefined;
          try {
            const problem = JSON.parse(text) as {
              detail?: string;
              title?: string;
              type?: string;
              errors?: { code?: string }[];
            };
            message = problemDisplayText(
              problem,
              problem.detail?.trim() || problem.title?.trim() || message,
            );
            code = problem.type?.split("?")[0]?.split("/").pop()?.replace(/#.*$/, "") || undefined;
          } catch {
            // A non-problem body keeps the generic message.
          }
          if (code === "installation_changed") resetPlaybackCapabilitiesV2();
          throw new PlayerFetchError(
            response.status,
            message,
            code,
            text,
            retryAfterSecondsOf(response),
          );
        }
        const decision = decisionFromWireV2(
          JSON.parse(text) as components["schemas"]["PlaybackDecision"],
        );
        const sessionId = decision.playback_plan?.session_id ?? decision.session_id;
        if (decision.playback_plan && sessionId) {
          registerSessionMutations(sessionId, installationId);
        }
        return decision;
      } finally {
        clearTimeout(timer);
        options.signal?.removeEventListener("abort", onAbort);
      }
    } catch (error) {
      if (options.signal?.aborted) throw error;
      if (!isTransientPlayerRequestError(error) || Date.now() >= deadline) throw error;
      if (error instanceof PlayerFetchError && error.status === 500) serverFailures++;
      if (serverFailures >= START_MAX_SERVER_FAILURES) throw error;
      // The server said when to come back (storage that is away answers 503
      // with `Retry-After`). Asking sooner cannot help, and when that moment
      // is past this start's budget the caller decides what to do meanwhile.
      const askedWaitMs =
        error instanceof PlayerFetchError && error.retryAfterSeconds !== undefined
          ? error.retryAfterSeconds * 1000
          : 0;
      if (askedWaitMs > deadline - Date.now()) throw error;
      await pause(
        Math.max(askedWaitMs, Math.min(5_000, 500 * 2 ** attempt, deadline - Date.now())),
        options.signal,
      );
      if (Date.now() >= deadline) throw error;
    }
  }
}

/** The start body for these capabilities, or a plain Error when they rule v2 playback out. */
function startBody(config: PlayerConfig, cap: PlaybackCapabilitiesV2, body: StartRequestV3) {
  if (cap.state === "not_configured") throw new Error(t("web.player.error.notConfigured"));
  if (cap.state !== "available" || !cap.allowed || !cap.installation_id)
    throw new Error(t("web.player.error.notAvailableForAccount"));
  if (!cap.protocol_versions.includes(3))
    throw new Error(t("web.player.error.protocolUnsupported"));
  if (body.allow_alternate_versions === false && !cap.features.includes("fixed_media_file_v1"))
    throw new Error(t("web.player.error.fixedVersionUnsupported"));
  const installationId = cap.installation_id;
  const wire = bufferingQualityWire(body, cap.features);
  if (config.partyGuest) {
    // The file and the profile are the host's, and the guest never learns them.
    const { file_id: _file, profile_id: _profile, ...guestWire } = wire;
    const payload = JSON.stringify({
      ...guestWire,
      installation_id: installationId,
      selection_revision: config.partyGuest.getSelectionRevision(),
    });
    return { installationId, payload };
  }
  const payload = JSON.stringify({
    ...wire,
    file_id: String(body.file_id),
    installation_id: installationId,
  } satisfies components["schemas"]["PlaybackStartBody"]);
  return { installationId, payload };
}

/**
 * Adds what the server's `features` allow: `buffering_quality_v1` with the
 * estimate's source and `learned_limit`, `playback_plan_summary_v1`, and
 * `parallel_range_origin_v1`. A server without the feature rejects those
 * fields, so they are dropped. An
 * estimate without a source stays without one: a repeated step-down estimate
 * is not a new observation.
 */
export function bufferingQualityWire<T extends StartRequestV3 | ReplanRequestV3>(
  body: T,
  features: readonly string[],
): T {
  const result = { ...body, client_features: [...(body.client_features ?? [])] };
  // Older servers apply a single depth list. Preserve their native High 10
  // route even when a different decoder (e.g. hls.js) is limited to 8 bits.
  const decoders = body.client_capabilities.video_decode;
  const native = body.client_playback_context.deliveries.progressive;
  const nativeHigh10 =
    native?.video_codecs.includes("h264") && !native.features.includes(FEATURE_H264_8BIT_ONLY_V3);
  if (
    decoders &&
    !nativeHigh10 &&
    !features.includes(FEATURE_H264_8BIT_ONLY_V3) &&
    Object.values(body.client_playback_context.deliveries).some(
      (route) =>
        route.enabled &&
        route.supported_on_device &&
        route.features.includes(FEATURE_H264_8BIT_ONLY_V3),
    )
  ) {
    result.client_capabilities = {
      ...body.client_capabilities,
      video_decode: decoders.map((d) => (d.codec === "h264" ? { ...d, bit_depths: [8] } : d)),
    };
  }
  if (features.includes("buffering_quality_v1")) {
    if (!result.client_features.includes("buffering_quality_v1"))
      result.client_features.push("buffering_quality_v1");
  } else {
    delete result.bandwidth_estimate_source;
    delete result.observed_throughput_kbps;
    delete result.learned_limit;
    result.client_features = result.client_features.filter((f) => f !== "buffering_quality_v1");
  }
  if (
    features.includes("playback_plan_summary_v1") &&
    !result.client_features.includes("playback_plan_summary_v1")
  )
    result.client_features.push("playback_plan_summary_v1");
  if (
    features.includes("parallel_range_origin_v1") &&
    !result.client_features.includes("parallel_range_origin_v1")
  )
    result.client_features.push("parallel_range_origin_v1");
  return result;
}
