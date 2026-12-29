import { problemId } from "./v2/problemId";

/** The problem id of a 401 Problem Details response, or null. */
export async function unauthorizedProblemId(res: Response): Promise<string | null> {
  if (res.status !== 401) return null;
  try {
    const body = (await res.clone().json()) as { type?: unknown };
    return typeof body.type === "string" ? problemId({ type: body.type }) : null;
  } catch {
    return null;
  }
}

/**
 * Whether a refused refresh means the server will never accept this session
 * again: 401 `session_expired`, sent for a session that was revoked or expired
 * or whose account was disabled or deleted. The server also answers its own
 * failures (a database error, say) with 401 `invalid_token`, so no other
 * refusal ends a session that is in use. A request refused with
 * `token_refresh_required` is refreshed and retried like any other 401; only
 * the refresh's own answer can end the session.
 */
export async function isSessionRejection(res: Response): Promise<boolean> {
  return (await unauthorizedProblemId(res)) === "session_expired";
}

/** Whether a failed refresh is the server's 503 `provider_unavailable`. */
export async function isProviderOutage(res: Response): Promise<boolean> {
  if (res.status !== 503) return false;
  try {
    const body = (await res.clone().json()) as { type?: unknown };
    return (
      typeof body.type === "string" && problemId({ type: body.type }) === "provider_unavailable"
    );
  } catch {
    return false;
  }
}

/**
 * A refresh the server did not refuse: a 5xx (a fail_closed provider outage
 * answers 503 provider_unavailable and says the session stays valid), a
 * timeout, a rate limit or no network. The stored session may still work
 * once it passes, so these must not discard it.
 */
export function isTransientRefreshFailure(status: number): boolean {
  return status >= 500 || status === 408 || status === 429;
}
