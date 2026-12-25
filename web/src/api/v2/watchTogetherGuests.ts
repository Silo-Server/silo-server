/** Invites to a Watch Party for people without an account. Only the host may use them. */
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2 } from "./request";

/** An unused link, or someone who joined with one. */
export interface WatchTogetherGuest {
  id: string;
  state: "invited" | "joined";
  display_name?: string;
  connected?: boolean;
  watching?: boolean;
  created_at: string;
  expires_at?: string;
  joined_at?: string;
}

export interface WatchTogetherGuestList {
  items: WatchTogetherGuest[];
  /** How many guests and unused links the party may have together. */
  limit: number;
}

const send = v2 as unknown as (operation: string, options: object) => Promise<unknown>;

async function asHost<T>(operation: string, path: Record<string, string>): Promise<T> {
  const authority = captureProfileRequestContext();
  if (!authority) throw new StaleApiRequestContextError();
  const result = await send(operation, {
    path,
    profileContext: authority,
    retryAuthentication: false,
  });
  if (!isCapturedProfileAuthorityActive(authority)) throw new StaleApiRequestContextError();
  return result as T;
}

/** Makes a link one person can use once. The server never shows it again. */
export function createGuestInvite(roomId: string) {
  return asHost<{ guest: WatchTogetherGuest; invite_path: string }>(
    "POST /api/v2/watch-together/rooms/{room_id}/guest-invites",
    { room_id: roomId },
  );
}

export function listGuests(roomId: string) {
  return asHost<WatchTogetherGuestList>("GET /api/v2/watch-together/rooms/{room_id}/guests", {
    room_id: roomId,
  });
}

/** Cancels an unused link, or removes the guest who joined with it. */
export function endGuest(roomId: string, guestId: string) {
  return asHost<void>("DELETE /api/v2/watch-together/rooms/{room_id}/guests/{guest_id}", {
    room_id: roomId,
    guest_id: guestId,
  });
}
