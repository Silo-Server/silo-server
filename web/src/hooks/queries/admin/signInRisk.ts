// The accounts a sign-in switch change would leave with no way in
// (listSignInAccountsAtRisk), for the Silo app group on Settings → Sign-in.
// The rule is in docs/architecture/app-keys.md ("The switch").
import { useQuery } from "@tanstack/react-query";

import { captureSessionIdentity } from "@/api/client";
import { v2, type V2Result } from "@/api/v2/request";

import { adminKeys } from "../keys";

export type SignInRiskChange = "app_keys_off" | "local_passwords_off";
export type AccountAtRisk = V2Result<"GET /api/v2/admin/sign-in/accounts-at-risk">["items"][number];

export const signInRiskKeys = {
  // Under the admin users prefix, so an account write (a password set, a
  // provider account linked) refreshes it.
  accounts: (change: SignInRiskChange) =>
    [...adminKeys.users(), "accounts-at-risk", change] as const,
};

/**
 * Every account `change` leaves with no way in, with each one's live sign-in
 * link expiry for app keys. Never cached past its last viewer: each opening
 * of the turn-off dialog reads it again, so a stale list can't enable the
 * button.
 */
export function useAccountsAtRisk(change: SignInRiskChange, enabled: boolean) {
  return useQuery({
    queryKey: signInRiskKeys.accounts(change),
    queryFn: async () =>
      (await v2("GET /api/v2/admin/sign-in/accounts-at-risk", { query: { change } })).items,
    enabled,
    staleTime: 0,
    gcTime: 0,
    retry: false,
  });
}

/**
 * Whether this browser's own login session was opened by a Silo app key
 * (listSessions' current_session). Turning app keys off ends such a session.
 */
export function useOwnSessionOpenedByKey(enabled: boolean) {
  const session = captureSessionIdentity();
  return useQuery({
    queryKey: ["own-session-opened-by-key", session.serverOrigin, session.authContextVersion],
    queryFn: async () => {
      const result = await v2("GET /api/v2/auth/sessions", { query: { limit: 1 } });
      return Boolean(result.current_session?.device_key_id);
    },
    enabled,
    staleTime: 0,
    retry: false,
  });
}
