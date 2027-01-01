import {
  queryOptions,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { listPersonalApiKeysPage, type PersonalAPIKey } from "@/api/v2/personalApiKeys";
import { isNotFoundProblem, v2, type V2Body, type V2Result } from "@/api/v2/request";
import { accountKeys } from "@/hooks/queries/account";
import { compatKeys } from "@/hooks/queries/keys";

export type AccountSecondFactor = V2Result<"GET /api/v2/account/second-factor">;
export type TOTPEnrollment = V2Result<"POST /api/v2/account/second-factor/totp">;

export const secondFactorKeys = {
  capability: ["auth", "second-factor-capability"] as const,
  account: accountKeys.secondFactor(),
  apiKeys: ["personalApiKeys", "second-factor-setup"] as const,
};

/** What the server offers; null from a server without two-step sign-in. */
export const secondFactorCapabilityQuery = queryOptions({
  queryKey: secondFactorKeys.capability,
  queryFn: async () => {
    try {
      return await v2("GET /api/v2/auth/second-factor/capability", { retryAuthentication: false });
    } catch (error) {
      if (isNotFoundProblem(error)) return null;
      throw error;
    }
  },
  staleTime: 30_000,
  retry: 1,
  // Signing in waits for it: offline it has to fail, not pause.
  networkMode: "always",
});

const accountSecondFactorQuery = queryOptions({
  queryKey: secondFactorKeys.account,
  queryFn: () => v2("GET /api/v2/account/second-factor"),
  // Another tab or device may have changed it, or used a recovery code.
  refetchOnWindowFocus: "always",
});

export function useAccountSecondFactor(enabled: boolean) {
  return useQuery({ ...accountSecondFactorQuery, enabled });
}

/** The account's state right now, or null when the server doesn't answer. */
export function rereadAccountSecondFactor(
  client: QueryClient,
): Promise<AccountSecondFactor | null> {
  return client.fetchQuery({ ...accountSecondFactorQuery, staleTime: 0 }).catch(() => null);
}

/** Every API key of the account, as its main profile sees them, for the setup's list. */
export function useAccountApiKeys(enabled: boolean) {
  return useQuery({
    queryKey: secondFactorKeys.apiKeys,
    enabled,
    staleTime: 0,
    gcTime: 0,
    queryFn: async () => {
      const keys: PersonalAPIKey[] = [];
      let cursor: string | undefined;
      do {
        const page = await listPersonalApiKeysPage(cursor);
        keys.push(...page.items);
        cursor = page.nextCursor;
      } while (cursor);
      return keys;
    },
  });
}

// Bound to the profile active at submit: the server checks that it is the main one.
const actingProfile = () => ({
  profileContext: captureProfileRequestContext() ?? undefined,
  retryAuthentication: false,
});

function refreshSignInState(client: QueryClient) {
  // A changed second step can end other sign-ins and remove API keys.
  for (const queryKey of [
    accountKeys.passwordCapability(),
    ["login-sessions"],
    ["personalApiKeys"],
    compatKeys.all,
  ]) {
    void client.invalidateQueries({ queryKey });
  }
  return client.invalidateQueries({ queryKey: secondFactorKeys.account });
}

export function useBeginTOTPEnrollment() {
  const client = useQueryClient();
  return useMutation({
    retry: false,
    // The answer holds the app's key.
    gcTime: 0,
    mutationFn: (body: V2Body<"POST /api/v2/account/second-factor/totp">) =>
      v2("POST /api/v2/account/second-factor/totp", { body, ...actingProfile() }),
    // It may have used up a recovery code.
    onSettled: () => void client.invalidateQueries({ queryKey: secondFactorKeys.account }),
  });
}

export function useConfirmTOTPEnrollment() {
  const client = useQueryClient();
  return useMutation({
    retry: false,
    gcTime: 0,
    mutationFn: (body: V2Body<"POST /api/v2/account/second-factor/totp/confirm">) =>
      v2("POST /api/v2/account/second-factor/totp/confirm", { body, ...actingProfile() }),
    onSuccess: () => void refreshSignInState(client),
  });
}

export function useRemoveTOTP() {
  const client = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (body: V2Body<"POST /api/v2/account/second-factor/totp/remove">) =>
      v2("POST /api/v2/account/second-factor/totp/remove", { body, ...actingProfile() }),
    onSuccess: () => void refreshSignInState(client),
  });
}

export function useRegenerateRecoveryCodes() {
  const client = useQueryClient();
  return useMutation({
    retry: false,
    gcTime: 0,
    mutationFn: (body: V2Body<"POST /api/v2/account/second-factor/recovery-codes">) =>
      v2("POST /api/v2/account/second-factor/recovery-codes", { body, ...actingProfile() }),
    // Settled: a lost answer may still have replaced the codes.
    onSettled: () => void refreshSignInState(client),
  });
}
