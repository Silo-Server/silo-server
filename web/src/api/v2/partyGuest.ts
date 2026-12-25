/**
 * The operations of a Watch Party guest without an account. They carry the
 * guest pass and nothing of an account that may be signed in here, so they
 * must not go through the session client.
 */
import { getDeviceHeaders } from "../deviceIdentity";
import { V2_CLIENT_HEADERS } from "./clientHeaders";
import { problemId } from "./problemId";
import type { components } from "./schema";

const BASE = "/api/v2/watch-party-guest";
const TIMEOUT_MS = 15_000;

export const GUEST_SOCKET_PROTOCOL = "silo.room.guest.v1";
export const GUEST_PLAYBACK_PATH = `${BASE}/playback`;

type Schemas = components["schemas"];
export type PartyInvite = Schemas["WatchPartyGuestLookupOutputBody"];
export type PartyGuestRoom = Schemas["GuestSnapshot"];
export type PartyGuestTitle = Schemas["WatchPartyGuestTitle"];

/** Why a guest's place in the party ended. */
export type PartyGuestEndReason =
  | "left"
  | "removed"
  | "revoked"
  | "expired"
  | "room_ended"
  | "disabled"
  | "not_allowed"
  | "admin"
  | "unknown";

const END_REASONS: readonly string[] = [
  "left",
  "removed",
  "revoked",
  "expired",
  "room_ended",
  "disabled",
  "not_allowed",
  "admin",
];

export function partyGuestEndReason(reason: unknown): PartyGuestEndReason {
  return typeof reason === "string" && END_REASONS.includes(reason)
    ? (reason as PartyGuestEndReason)
    : "unknown";
}

/** A refused guest request. A request that got no answer rejects with the fetch error. */
export class PartyGuestError extends Error {
  constructor(
    readonly status: number,
    /** The problem's identifier, or "" when the body was no problem document. */
    readonly type: string,
    readonly reason?: string,
  ) {
    super(`${status} ${type}`);
    this.name = "PartyGuestError";
  }
}

export async function partyGuestError(response: Response): Promise<PartyGuestError> {
  const body = (await response.json().catch(() => null)) as {
    type?: unknown;
    reason?: unknown;
  } | null;
  return new PartyGuestError(
    response.status,
    typeof body?.type === "string" ? problemId({ type: body.type }) : "",
    typeof body?.reason === "string" ? body.reason : undefined,
  );
}

/** Why this refusal ends the guest's place for good, or null when it does not. */
export function seatEndReason(error: unknown): PartyGuestEndReason | null {
  if (!(error instanceof PartyGuestError)) return null;
  if (error.type === "watch_party_guest_ended") return partyGuestEndReason(error.reason);
  return error.status === 401 ? "unknown" : null;
}

async function request<T>(
  method: string,
  path: string,
  { pass, body }: { pass?: string; body?: unknown } = {},
): Promise<T> {
  const response = await fetch(`${BASE}${path}`, {
    method,
    // No cookie of a signed-in account either.
    credentials: "omit",
    headers: {
      ...V2_CLIENT_HEADERS,
      ...getDeviceHeaders(),
      Accept: "application/json",
      ...(body === undefined ? {} : { "Content-Type": "application/json" }),
      ...(pass ? { Authorization: `Bearer ${pass}` } : {}),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(TIMEOUT_MS),
  });
  if (!response.ok) throw await partyGuestError(response);
  return (response.status === 204 ? undefined : await response.json()) as T;
}

/** Reads who an invitation is from. It never uses the invitation up. */
export function lookupInvite(inviteToken: string) {
  return request<PartyInvite>("POST", "/lookup", { body: { invite_token: inviteToken } });
}

/** Uses the invitation. Repeating it with the same pass returns the same seat. */
export function claimInvite(inviteToken: string, pass: string, displayName: string) {
  return request<Schemas["WatchPartyGuestClaimOutputBody"]>("POST", "/claim", {
    body: { invite_token: inviteToken, guest_pass: pass, display_name: displayName },
  });
}

export function readGuestSession(pass: string) {
  return request<Schemas["WatchPartyGuestSessionOutputBody"]>("GET", "/session", { pass });
}

export function leaveParty(pass: string) {
  return request<void>("DELETE", "/session", { pass });
}

export function mintGuestSocketTicket(pass: string) {
  return request<Schemas["WatchPartyGuestTicketOutputBody"]>("POST", "/ws-ticket", {
    pass,
  });
}

export function openGuestSocket(ticket: string): WebSocket {
  const url = new URL(`${BASE}/ws`, window.location.origin);
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  return new WebSocket(url.toString(), [GUEST_SOCKET_PROTOCOL, `silo.ticket.${ticket}`]);
}
