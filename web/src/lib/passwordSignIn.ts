import type { QueryClient } from "@tanstack/react-query";

import { V2ProblemError } from "@/api/v2/request";
import { secondFactorCapabilityQuery } from "@/hooks/queries/secondFactor";
import { t } from "@/i18n";

// How long signing in waits to learn whether this server can ask for a code,
// and how long it asks again when the answer turns out to matter.
const CAPABILITY_WAIT_MS = 1_000;
const CAPABILITY_REREAD_MS = 5_000;

/**
 * What the server offers, waiting at most `waitMs`: undefined when it has never
 * answered. `again` starts a new read in place of one still under way.
 */
async function capabilityWithin(
  client: QueryClient,
  waitMs: number,
  { again = false }: { again?: boolean } = {},
) {
  const { queryKey } = secondFactorCapabilityQuery;
  if (again) await client.cancelQueries({ queryKey, exact: true });
  let timer: ReturnType<typeof setTimeout> | undefined;
  const answered = await Promise.race([
    client.fetchQuery(secondFactorCapabilityQuery).catch(() => undefined),
    new Promise<undefined>((resolve) => {
      timer = setTimeout(() => resolve(undefined), waitMs);
    }),
  ]);
  clearTimeout(timer);
  return answered !== undefined ? answered : client.getQueryData(queryKey);
}

/**
 * Signs in with a password through `attempt`, which is told whether to say that
 * this page can ask for a code. An account with two-step sign-in gets
 * local_login_disabled from a page that didn't say so, so while the server hasn't
 * answered, that refusal is not taken to mean that passwords are off.
 *
 * Answers undefined when `left` aborts before an attempt: a password is not sent
 * for someone who is no longer on the page. An attempt under way isn't stopped.
 */
export async function signInAskingForCodes<T>(
  client: QueryClient,
  attempt: (secondFactor: boolean) => Promise<T>,
  left: AbortSignal | undefined,
): Promise<T | undefined> {
  const known = await capabilityWithin(client, CAPABILITY_WAIT_MS);
  if (left?.aborted) return undefined;
  try {
    return await attempt(known?.sign_in === true);
  } catch (error) {
    const unclear =
      known === undefined &&
      error instanceof V2ProblemError &&
      error.problemType === "local_login_disabled";
    if (!unclear) throw error;
    const reread = await capabilityWithin(client, CAPABILITY_REREAD_MS, { again: true });
    if (left?.aborted) return undefined;
    if (reread === undefined) throw new Error(t("web.auth.appSignIn.failed"), { cause: error });
    if (!reread?.sign_in) throw error;
  }
  return attempt(true);
}
