import { useQuery, type QueryClient } from "@tanstack/react-query";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import { deviceTimeZone } from "@/lib/datetime";
import { wrappedSeason } from "./wrappedSeason";

// Refuse to start a read for a profile that is no longer active, and discard
// a response that arrives after the profile changed.
export async function readAsProfile<T>(
  context: ProfileRequestContextSnapshot | null,
  read: (profileContext: ProfileRequestContextSnapshot) => Promise<T>,
) {
  if (!context || !isCapturedProfileAuthorityActive(context))
    throw new StaleApiRequestContextError();
  const value = await read(context);
  if (!isCapturedProfileAuthorityActive(context)) throw new StaleApiRequestContextError();
  return value;
}

export function useWrappedAccess(profileId: string | undefined, server: boolean) {
  const context = captureProfileRequestContext();
  const scope = JSON.stringify([
    context?.serverOrigin,
    context?.authContextVersion,
    context?.profileId,
    context?.profileTokenGeneration,
  ]);
  const active = !!context && context.profileId === profileId;
  const capability = useQuery({
    queryKey: ["wrapped-capabilities", scope],
    enabled: !server && active,
    queryFn: ({ signal }) =>
      readAsProfile(context, (profileContext) =>
        v2("GET /api/v2/history/wrapped/capabilities", { profileContext, signal }),
      ),
    retry: false,
  });
  if (
    !active ||
    (!server &&
      (capability.isError || capability.data?.state !== "available" || !capability.data.allowed))
  )
    return null;
  return { context, scope, invitations: capability.data?.invitations === true };
}

export interface WrappedAccess {
  context: ProfileRequestContextSnapshot;
  scope: string;
}

export function invitationKey(scope: string, server: boolean, year: number) {
  return ["wrapped-invitation", scope, server, year] as const;
}

// A single-attempt write can use a rotated access token only while the
// original account, server, profile and PIN proof are still active.
function requireInvitationContext(original: ProfileRequestContextSnapshot) {
  const current = captureProfileRequestContext();
  if (
    !current ||
    !isCapturedProfileAuthorityActive(original) ||
    current.profileTokenGeneration !== original.profileTokenGeneration
  )
    throw new StaleApiRequestContextError();
  return current;
}

export async function invitationRequest(
  context: ProfileRequestContextSnapshot,
  server: boolean,
  year: number,
  action: "claim" | "dismiss",
) {
  if (wrappedSeason() !== year) throw new StaleApiRequestContextError();
  const options = {
    body: { year, tz: deviceTimeZone(), action },
    profileContext: requireInvitationContext(context),
    retryAuthentication: false,
  };
  const result = server
    ? await v2("POST /api/v2/admin/insights/wrapped/invitation", options)
    : await v2("POST /api/v2/history/wrapped/invitation", options);
  requireInvitationContext(context);
  return result;
}

export function dismissWrapped(
  client: QueryClient,
  { context, scope }: WrappedAccess,
  server: boolean,
  year: number,
) {
  const queryKey = invitationKey(scope, server, year);
  void client.cancelQueries({ queryKey });
  client.setQueriesData({ queryKey }, { state: "hidden" });
  // This is a convenience. A failed save can leave the invitation for the next visit.
  void invitationRequest(context, server, year, "dismiss").catch(() => {});
}
