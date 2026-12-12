import type { components } from "@/api/v2/schema";
import type { PlayerConfig } from "./context/PlayerConfigContext";
import { playerFetchResponse } from "./player-fetch";
import { playerV2Origin } from "./player-v2";
import type { RouteEventV3 } from "./protocol-v3";
import { sessionInstallation } from "./session-mutations";
import { randomUUID } from "@/lib/uuid";

type RouteEventBody = components["schemas"]["PlaybackRouteEventBody"];

/** The longest a start or a connection read waits for plan summaries in flight. */
export const PLAN_SUMMARY_WAIT_MS = 1_000;

/** The `plan_summary` reports sent and not yet answered. */
const planSummariesInFlight = new Set<Promise<void>>();

/**
 * Resolves once every `plan_summary` report sent so far has been answered, or
 * after PLAN_SUMMARY_WAIT_MS, whichever is first. A playback start and a
 * connection read wait on it, so the server has applied the ending plan's
 * recovery evidence before it plans the next one or reports the connection.
 */
export function planSummariesSettled(): Promise<void> {
  if (planSummariesInFlight.size === 0) return Promise.resolve();
  let timer: ReturnType<typeof setTimeout> | undefined;
  return Promise.race([
    Promise.allSettled(planSummariesInFlight).then(() => undefined),
    new Promise<void>((resolve) => {
      timer = setTimeout(resolve, PLAN_SUMMARY_WAIT_MS);
    }),
  ]).finally(() => clearTimeout(timer));
}

/**
 * Reports a route event for a v2 attempt. Diagnostics never control
 * playback: the event carries a fresh id, is sent once, and any failure is
 * swallowed. A lost 202 is not retried by this helper; a caller that does
 * retry must reuse the same event_id. `keepalive` lets the request outlive
 * a page that is closing. A `plan_summary` is tracked until it is answered
 * (see planSummariesSettled).
 */
export function reportRouteEventV2(
  config: PlayerConfig,
  installationId: string,
  event: RouteEventV3,
  options?: { keepalive?: boolean },
): Promise<void> {
  const sent = sendRouteEventV2(config, installationId, event, options);
  if (event.event === "plan_summary") {
    planSummariesInFlight.add(sent);
    const answered = () => planSummariesInFlight.delete(sent);
    sent.then(answered, answered);
  }
  return sent;
}

async function sendRouteEventV2(
  config: PlayerConfig,
  installationId: string,
  event: RouteEventV3,
  { keepalive = false }: { keepalive?: boolean } = {},
): Promise<void> {
  const payload: RouteEventBody = {
    ...event,
    installation_id: installationId,
    event_id: randomUUID(),
  } as RouteEventBody;
  try {
    await playerFetchResponse(config, `${playerV2Origin(config)}/api/v2/playback/route-events`, {
      method: "POST",
      headers: { Accept: "application/json" },
      body: JSON.stringify(payload),
      ...(keepalive ? { keepalive: true } : { signal: AbortSignal.timeout(5000) }),
    });
  } catch {
    // Dropped, never retried.
  }
}

/** Reports a route event for a registered v2 session; a v1 session is skipped. */
export function reportSessionRouteEventV2(
  config: PlayerConfig,
  sessionId: string,
  event: RouteEventV3,
  options?: { keepalive?: boolean },
): Promise<void> {
  const installationId = sessionInstallation(sessionId);
  if (!installationId) return Promise.resolve();
  return reportRouteEventV2(config, installationId, event, options);
}
