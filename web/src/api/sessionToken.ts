interface SessionClaims {
  sessionId: string;
  userId: number;
  impersonatorUserId: number | null;
}

/**
 * Who an access or refresh token is for, or null when it can't be read. The
 * claims are read without verifying the token, so they only tell this
 * browser's own stored tokens apart; the server alone decides what a token
 * allows.
 */
function readSessionClaims(token: string): SessionClaims | null {
  const payload = token.split(".")[1];
  if (!payload) return null;
  try {
    const claims = JSON.parse(atob(payload.replace(/-/g, "+").replace(/_/g, "/"))) as {
      session_id?: unknown;
      user_id?: unknown;
      impersonator_user_id?: unknown;
    };
    if (typeof claims.session_id !== "string" || typeof claims.user_id !== "number") return null;
    return {
      sessionId: claims.session_id,
      userId: claims.user_id,
      impersonatorUserId:
        typeof claims.impersonator_user_id === "number" ? claims.impersonator_user_id : null,
    };
  } catch {
    return null;
  }
}

/** Whether both tokens name the same login session, which token rotation keeps. */
export function isSameLoginSession(a: string, b: string): boolean {
  const first = readSessionClaims(a);
  return first !== null && first.sessionId === readSessionClaims(b)?.sessionId;
}

/**
 * Whether the tokens are known to be for different accounts. Viewing as a
 * user counts as a different account from that user's own sign-in. A token
 * that can't be read answers false: nothing shows a difference.
 */
export function areDifferentAccounts(a: string, b: string): boolean {
  const first = readSessionClaims(a);
  const second = readSessionClaims(b);
  if (!first || !second) return false;
  return first.userId !== second.userId || first.impersonatorUserId !== second.impersonatorUserId;
}
