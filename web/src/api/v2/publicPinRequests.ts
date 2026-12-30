import { API_READ_TIMEOUT_MS } from "../requestDeadline";
import { v2, V2TransportError } from "./request";
import type { components } from "./schema";

/** What a TV's PIN request shows the phone that scanned its code. */
export type PinRequestSummary = components["schemas"]["PINRequestSummary"];
export type PinRequestVerification = components["schemas"]["PINRequestCheck"];

/** Finds the request a scanned code belongs to. */
export async function lookupPinRequest(
  code: string,
  signal: AbortSignal,
): Promise<PinRequestSummary> {
  const result = await v2("POST /api/v2/pin-requests/lookup", {
    body: { code },
    signal,
    retryAuthentication: false,
    timeoutMs: API_READ_TIMEOUT_MS,
  });
  if (typeof result?.status !== "string" || typeof result.profile_name !== "string") {
    throw new V2TransportError("lookupPINRequest", 200, "Invalid PIN request response");
  }
  return result;
}

/** Checks a PIN once. Never replayed: every check counts against the code. */
export async function verifyPinRequest(
  code: string,
  pin: string,
  signal: AbortSignal,
): Promise<PinRequestVerification> {
  const result = await v2("POST /api/v2/pin-requests/verify", {
    body: { code, pin },
    signal,
    retryAuthentication: false,
    // A phone that lost its connection must not leave the form waiting.
    timeoutMs: API_READ_TIMEOUT_MS,
  });
  if (typeof result?.valid !== "boolean" || typeof result.status !== "string") {
    throw new V2TransportError("verifyPINRequestByCode", 200, "Invalid PIN check response");
  }
  return result;
}
