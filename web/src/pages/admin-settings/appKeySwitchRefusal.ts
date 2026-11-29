import type { QueryClient } from "@tanstack/react-query";

import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { adminKeys } from "@/hooks/queries/keys";
import type { useT } from "@/i18n";

const P = "web.admin.settings.signIn.appKeys";

/**
 * The detail of the Owner rule's refusal (ErrOwnerProtected, rendered by
 * ownerError in internal/api/handlers/owner.go). The native API answers it
 * as a plain permission_denied, like the route's other 403s (an admin who
 * lost the role, a locked profile), so the detail is what tells it apart.
 */
const OWNER_PROTECTED_DETAIL = "Only the server owner can change the owner account";

export function isOwnerRefusal(error: unknown) {
  return (
    error instanceof V2ProblemError &&
    error.status === 403 &&
    error.problemType === "permission_denied" &&
    error.problem.detail === OWNER_PROTECTED_DETAIL
  );
}

/**
 * The text for a refused switch write that neither confirmation explains in
 * its own words. A 412 means the settings were saved elsewhere since the page
 * read them: read them again so a retry carries the new validator. Staged
 * edits pin the old one, so a retry or a save meets the same 412 until they
 * are discarded, as the text says.
 */
export function switchRefusalText(
  error: unknown,
  t: ReturnType<typeof useT>,
  queryClient: QueryClient,
): string {
  if (error instanceof V2ProblemError && error.status === 412) {
    void queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() });
    return t(`${P}.settingsChanged`);
  }
  return v2ErrorText(error, t(`${P}.saveFailed`));
}
