/**
 * The operations of a Watch Party guest without an account. They carry the
 * guest pass and nothing of an account that may be signed in here, so they
 * must not go through the session client.
 */
import type { WatchTogetherPlaybackState, WatchTogetherRoomPhase } from "@/lib/watchTogether";
import { getDeviceHeaders } from "../deviceIdentity";
import { V2_CLIENT_HEADERS } from "./clientHeaders";
import { problemId } from "./problemId";

const BASE = "/api/v2/watch-party-guest";
const TIMEOUT_MS = 15_000;

export const GUEST_SOCKET_PROTOCOL = "silo.room.guest.v1";
export const GUEST_PLAYBACK_PATH = `${BASE}/playback`;

export interface PartyInvite {
  host_name: string;
  server_name: string;
  expires_at: string;
}

export interface PartyGuest {
  id: string;
  display_name: string;
}

export interface PartyGuestMember {
  display_name: string;
  is_host: boolean;
  is_self: boolean;
  is_guest: boolean;
  is_ready?: boolean;
  is_buffering?: boolean;
}

export interface PartyGuestRoom {
  room_id: string;
  phase: WatchTogetherRoomPhase;
  playback_state: WatchTogetherPlaybackState;
  selection_revision: number;
  is_paused: boolean;
  anchor_position_seconds: number;
  anchor_updated_at: string;
  generation: number;
  host_name: string;
  host_connected: boolean;
  can_start: boolean;
  up_next?: { starts_at: string };
  self_ignore_wait: boolean;
  attached_session_id?: string;
  members: PartyGuestMember[];
}

export interface PartyGuestAudioTrack {
  id: string;
  index: number;
  language?: string;
  label?: string;
  codec?: string;
  channels?: number;
  default?: boolean;
}

export interface PartyGuestTitle {
  selection_revision: number;
  type: "movie" | "episode";
  title: string;
  series_title?: string;
  season_number?: number;
  episode_number?: number;
  year?: number;
  duration_seconds?: number;
  poster_url?: string;
  poster_thumbhash?: string;
  backdrop_url?: string;
  backdrop_thumbhash?: string;
  audio_tracks?: PartyGuestAudioTrack[];
}

export interface PartyGuestSession {
  guest: PartyGuest;
  room: PartyGuestRoom;
  title?: PartyGuestTitle;
}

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
  return request<{ guest: PartyGuest; room_id: string; socket_protocol: string }>(
    "POST",
    "/claim",
    { body: { invite_token: inviteToken, guest_pass: pass, display_name: displayName } },
  );
}

export function readGuestSession(pass: string) {
  return request<PartyGuestSession>("GET", "/session", { pass });
}

export function leaveParty(pass: string) {
  return request<void>("DELETE", "/session", { pass });
}

export function mintGuestSocketTicket(pass: string) {
  return request<{ ticket: string; expires_at: string; protocol: string }>("POST", "/ws-ticket", {
    pass,
  });
}

export function openGuestSocket(ticket: string): WebSocket {
  const url = new URL(`${BASE}/ws`, window.location.origin);
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  return new WebSocket(url.toString(), [GUEST_SOCKET_PROTOCOL, `silo.ticket.${ticket}`]);
}
