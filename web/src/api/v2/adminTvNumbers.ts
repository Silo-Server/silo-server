/** The admin side of numbering TV channels: working out what a move changes, writing exactly that, and undoing it. */
import { requireAdminAuthority } from "./adminAuthority";
import { captureAdminTvAuthority } from "./adminTv";
import { v2, V2ProblemError } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

export type AdminTvNumberPlace = Schemas["AdminTVNumberPlace"];
export type AdminTvNumberChange = Schemas["AdminTVNumberChange"];

/**
 * Puts channels at a number, or before or after one. Without `plan` nothing
 * is written: the answer is what would change, and the plan that names it.
 * With it exactly that is written, or nothing (isTvNumbersChanged).
 */
export async function numberAdminTvChannels(
  ids: readonly string[],
  place: AdminTvNumberPlace,
  {
    plan,
    profileContext = captureAdminTvAuthority(),
    signal,
  }: {
    plan?: string;
    profileContext?: ReturnType<typeof captureAdminTvAuthority>;
    signal?: AbortSignal;
  } = {},
): Promise<Schemas["AdminTVChannelNumberingResult"]> {
  requireAdminAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/tv/channels/numbers", {
    body: { channel_ids: [...ids], place, ...(plan ? { plan } : {}) },
    profileContext,
    signal,
    ...(plan ? { retryAuthentication: false } : {}),
  });
  requireAdminAuthority(profileContext);
  return result;
}

/** Undoes a numbering: each channel gets back what `changes` says it had. */
export async function undoAdminTvChannelNumbers(
  changes: readonly AdminTvNumberChange[],
  profileContext = captureAdminTvAuthority(),
): Promise<void> {
  requireAdminAuthority(profileContext);
  await v2("POST /api/v2/admin/tv/channels/numbers", {
    body: {
      restore: changes.map((change) => ({
        channel_id: change.channel_id,
        number: change.from,
        from: change.to,
        follows_source: change.followed_source,
      })),
    },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
}

/** Whether a numbering was refused, with nothing written, since the numbers are no longer as shown. */
export const isTvNumbersChanged = (error: unknown) =>
  error instanceof V2ProblemError &&
  error.status === 409 &&
  error.problem.errors?.[0]?.code === "numbers_changed";
