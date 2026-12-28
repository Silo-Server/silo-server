/**
 * Minimal fetch wrapper for the player module.
 * Uses PlayerConfig for API base URL and auth — never imports app-specific code.
 */

import { V2_CLIENT_HEADERS } from "@/api/v2/clientHeaders";
import { t } from "@/i18n";
import type { PlayerConfig } from "./context/PlayerConfigContext";

interface PlayerErrorEnvelope {
  error?: string;
  message?: string;
}

export class PlayerFetchError extends Error {
  constructor(
    public status: number,
    message: string,
    public code?: string,
    public rawBody?: string,
    /** The answer's `Retry-After`, in seconds, when it carried one. */
    public retryAfterSeconds?: number,
  ) {
    super(message);
    this.name = "PlayerFetchError";
  }
}

/** A `Retry-After` header given in seconds; undefined when absent or not a number of seconds. */
export function retryAfterSecondsOf(response: Response): number | undefined {
  const seconds = Number(response.headers.get("Retry-After")?.trim() || NaN);
  return Number.isFinite(seconds) && seconds >= 0 ? seconds : undefined;
}

/** Why the server ended a playback session for good. */
export type PlaybackSessionEndReason = "ended" | "paused_timeout" | "no_progress";

function hasProblemType(error: PlayerFetchError, type: string): boolean {
  return error.code === type || error.rawBody?.includes(`/problems/${type}"`) === true;
}

/** The problem's `reason` member, or undefined when the body has none. */
function problemReason(error: PlayerFetchError): string | undefined {
  try {
    const problem = JSON.parse(error.rawBody ?? "") as { reason?: unknown };
    return typeof problem.reason === "string" ? problem.reason : undefined;
  } catch {
    return undefined;
  }
}

/**
 * Why the server answered that this playback session was ended for good, or
 * null when it did not: 410 `playback_session_paused_timeout` when the server
 * ended it after it stayed paused too long (the video player advertises
 * `paused_timeout_v1`), and 410 `playback_session_ended` otherwise, as after
 * an administrator stops a player that did not confirm the command. A
 * `playback_session_ended` with reason `no_progress` is the server ending a
 * play that made no playback progress for a long time. The player exits
 * instead of starting a fresh session.
 */
export function playbackSessionEndReason(error: unknown): PlaybackSessionEndReason | null {
  if (!(error instanceof PlayerFetchError) || error.status !== 410) return null;
  if (hasProblemType(error, "playback_session_paused_timeout")) return "paused_timeout";
  if (hasProblemType(error, "playback_session_ended")) {
    return problemReason(error) === "no_progress" ? "no_progress" : "ended";
  }
  return null;
}

/**
 * Whether the server answered that it no longer has this playback session:
 * 404 `not_found` for a request on it, after the player's own sign-in renewal.
 * An expiry of a session whose player went quiet, or a server that lost it,
 * answers this way, and unlike a 410 it asks the player to start over, as the
 * native clients do.
 */
export function isPlaybackSessionNotFound(error: unknown): boolean {
  return (
    error instanceof PlayerFetchError && error.status === 404 && hasProblemType(error, "not_found")
  );
}

/**
 * Whether a failed player request may succeed if it is sent again later: the
 * server answered 5xx, or never answered at all (network failure, timeout,
 * abort). A 4xx is the server's considered answer and is final.
 */
export function isTransientPlayerRequestError(error: unknown): boolean {
  if (error instanceof PlayerFetchError) return error.status >= 500;
  return error instanceof TypeError || error instanceof DOMException;
}

/**
 * The client, auth, profile and device headers every player request carries.
 * Credentials come from PlayerConfig so a host that embeds the player
 * elsewhere keeps control of them. The client identity is the one every web
 * v2 request sends; the server labels playback metrics with it.
 * `hasJsonBody` adds the JSON content type for a non-FormData body.
 */
export function playerRequestHeaders(
  config: PlayerConfig,
  base: HeadersInit | undefined,
  hasJsonBody: boolean,
): Record<string, string> {
  const headers: Record<string, string> = {
    ...V2_CLIENT_HEADERS,
    ...(base as Record<string, string>),
  };
  if (hasJsonBody) {
    headers["Content-Type"] = "application/json";
  }

  const token = config.getAccessToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }

  const profileId = config.getProfileId();
  if (profileId) {
    headers["X-Profile-Id"] = profileId;
  }

  const profileToken = config.getProfileToken?.();
  if (profileToken) {
    headers["X-Profile-Token"] = profileToken;
  }

  Object.assign(headers, config.getDeviceHeaders());
  return headers;
}

/**
 * Performs one authenticated request and retries a late 401 after rotating the
 * access token for the same account. Callers that need to decode a typed
 * response can share this boundary without reimplementing auth recovery.
 */
export async function playerFetchResponse(
  config: PlayerConfig,
  url: string,
  options: RequestInit = {},
): Promise<Response> {
  // Capture the auth context and token the headers are built from so a late
  // 401 can tell same-account token rotation apart from a changed viewer.
  const authContext = config.getAuthContext?.();
  const token = config.getAccessToken();
  const headers = playerRequestHeaders(
    config,
    options.headers,
    options.body != null && !(options.body instanceof FormData),
  );

  let res = await fetch(url, {
    ...options,
    headers,
  });

  if (
    res.status === 401 &&
    config.refreshToken &&
    config.getAuthContext?.() === authContext &&
    !options.signal?.aborted
  ) {
    // A late 401 may arrive after another request already rotated the token.
    const alreadyRefreshed = config.getAccessToken() !== token && config.getAccessToken() !== null;
    const refreshed = alreadyRefreshed || (await config.refreshToken());
    const refreshedToken = config.getAccessToken();
    if (
      refreshed &&
      refreshedToken &&
      config.getAuthContext?.() === authContext &&
      !options.signal?.aborted
    ) {
      // Keep the original profile/PIN, device, body, and abort signal. Only
      // same-account token rotation may change authority during this retry.
      res = await fetch(url, {
        ...options,
        headers: { ...headers, Authorization: `Bearer ${refreshedToken}` },
      });
    }
  }

  if (!res.ok) config.partyGuest?.onRefused?.(res.clone());
  return res;
}

/**
 * Performs an authenticated fetch against the configured API.
 * Returns the parsed JSON body for 2xx responses, undefined when the response
 * carries no body.
 * Throws PlayerFetchError for non-2xx responses.
 */
export async function playerFetch<T>(
  config: PlayerConfig,
  path: string,
  options: RequestInit = {},
): Promise<T> {
  const res = await playerFetchResponse(config, `${config.apiBaseUrl}${path}`, options);

  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText);
    let message = res.statusText || t("web.player.error.requestFailed");
    let code: string | undefined;

    if (text) {
      try {
        const parsed = JSON.parse(text) as PlayerErrorEnvelope;
        if (typeof parsed.message === "string" && parsed.message.trim().length > 0) {
          message = parsed.message.trim();
        } else if (text.trim().length > 0) {
          message = text.trim();
        }
        if (typeof parsed.error === "string" && parsed.error.trim().length > 0) {
          code = parsed.error.trim();
        }
      } catch {
        if (text.trim().length > 0) {
          message = text.trim();
        }
      }
    }

    throw new PlayerFetchError(res.status, message, code, text);
  }

  if (res.status === 204) {
    return undefined as T;
  }

  // Accepted operations may return either a JSON status object (for example
  // subtitle translation) or an empty acknowledgement (route diagnostics).
  // Inspect the payload rather than assigning body semantics to status 202.
  const text = await res.text();
  if (text.trim() === "") return undefined as T;
  return JSON.parse(text) as T;
}
