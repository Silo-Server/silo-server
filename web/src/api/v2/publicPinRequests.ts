import { API_READ_TIMEOUT_MS } from "../requestDeadline";
import { v2, V2TransportError } from "./request";

/** What a TV's PIN request shows the phone that scanned its code. */
export interface PinRequestSummary {
  status: string;
  profile_name: string;
  device_name: string;
  device_platform: string;
  server_name: string;
  server_id: string;
  expires_at: string;
}

export interface PinRequestVerification {
  valid: boolean;
  status: string;
}

// The generated contract does not declare these operations yet; once it does,
// call `v2` directly and take the types from the schema.
const send = v2 as unknown as (
  key: string,
  options: {
    body: Record<string, string>;
    signal: AbortSignal;
    retryAuthentication: false;
    timeoutMs: number;
  },
) => Promise<unknown>;

/** Finds the request a scanned code belongs to. */
export async function lookupPinRequest(
  code: string,
  signal: AbortSignal,
): Promise<PinRequestSummary> {
  const result = (await send("POST /api/v2/pin-requests/lookup", {
    body: { code },
    signal,
    retryAuthentication: false,
    timeoutMs: API_READ_TIMEOUT_MS,
  })) as PinRequestSummary | undefined;
  if (typeof result?.status !== "string" || typeof result.profile_name !== "string") {
    throw new V2TransportError("lookupPinRequest", 200, "Invalid PIN request response");
  }
  return result;
}

/** Checks a PIN once. Never replayed: every check counts against the code. */
export async function verifyPinRequest(
  code: string,
  pin: string,
  signal: AbortSignal,
): Promise<PinRequestVerification> {
  const result = (await send("POST /api/v2/pin-requests/verify", {
    body: { code, pin },
    signal,
    retryAuthentication: false,
    // A phone that lost its connection must not leave the form waiting.
    timeoutMs: API_READ_TIMEOUT_MS,
  })) as PinRequestVerification | undefined;
  if (typeof result?.valid !== "boolean" || typeof result.status !== "string") {
    throw new V2TransportError("verifyPinRequest", 200, "Invalid PIN check response");
  }
  return result;
}
