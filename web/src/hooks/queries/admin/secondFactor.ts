import { useMutation, useQueryClient } from "@tanstack/react-query";

import { captureAdminAuthority, requireAdminAuthority } from "@/api/v2/adminAuthority";
import { v2 } from "@/api/v2/request";
import { adminUsersKey } from "./userKeys";

/** Takes two-step sign-in off another account and ends its sign-ins. */
export function useResetAdminUserSecondFactor() {
  const client = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: async (userId: number) => {
      const authority = captureAdminAuthority();
      const result = await v2("POST /api/v2/admin/users/{user_id}/second-factor/reset", {
        path: { user_id: String(userId) },
        profileContext: authority,
        retryAuthentication: false,
      });
      requireAdminAuthority(authority);
      return result;
    },
    // Settled: a lost answer may still have reset it.
    onSettled: () => {
      void client.invalidateQueries({ queryKey: adminUsersKey() });
      void client.invalidateQueries({ queryKey: ["login-sessions"] });
    },
  });
}
