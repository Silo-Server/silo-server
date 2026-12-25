/** Invites to a Watch Party for people without an account. Only the host may use them. */
import {
  captureProfileRequestContextSnapshot,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2, type V2Result } from "./request";

export type WatchTogetherGuestList =
  V2Result<"GET /api/v2/watch-together/rooms/{room_id}/guests">;

/** An unused link, or someone who joined with one. */
export type WatchTogetherGuest = WatchTogetherGuestList["items"][number];

async function asHost<T>(
  send: (options: {
    profileContext: ProfileRequestContextSnapshot;
    retryAuthentication: false;
  }) => Promise<T>,
): Promise<T> {
  const authority = captureProfileRequestContext();
  if (!authority) throw new StaleApiRequestContextError();
  const result = await send({ profileContext: authority, retryAuthentication: false });
  if (!isCapturedProfileAuthorityActive(authority)) throw new StaleApiRequestContextError();
  return result;
}

/** Makes a link one person can use once. The server never shows it again. */
export function createGuestInvite(roomId: string) {
  return asHost((options) =>
    v2("POST /api/v2/watch-together/rooms/{room_id}/guest-invites", {
      ...options,
      path: { room_id: roomId },
    }),
  );
}

export function listGuests(roomId: string) {
  return asHost((options) =>
    v2("GET /api/v2/watch-together/rooms/{room_id}/guests", {
      ...options,
      path: { room_id: roomId },
    }),
  );
}

/** Cancels an unused link, or removes the guest who joined with it. */
export function endGuest(roomId: string, guestId: string) {
  return asHost((options) =>
    v2("DELETE /api/v2/watch-together/rooms/{room_id}/guests/{guest_id}", {
      ...options,
      path: { room_id: roomId, guest_id: guestId },
    }),
  );
}
