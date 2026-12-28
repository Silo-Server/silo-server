/** Invites to a Watch Party for people without an account. Only the host may use them. */
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2 } from "./request";
import type { components } from "./schema";

/** A link that still works, or someone who joined with one. */
export type WatchTogetherGuest = components["schemas"]["WatchTogetherGuest"];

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

/**
 * Makes a link for one person or, when reusable, for anyone who has it. The
 * server never shows it again.
 */
export function createGuestInvite(roomId: string, reusable: boolean) {
  return asHost<components["schemas"]["WatchTogetherGuestInviteOutputBody"]>((options) =>
    v2("POST /api/v2/watch-together/rooms/{room_id}/guest-invites", {
      ...options,
      path: { room_id: roomId },
      body: { reusable },
    }),
  );
}

export function listGuests(roomId: string) {
  return asHost<components["schemas"]["WatchTogetherGuestListOutputBody"]>((options) =>
    v2("GET /api/v2/watch-together/rooms/{room_id}/guests", {
      ...options,
      path: { room_id: roomId },
    }),
  );
}

/** Cancels a link, or removes the guest who joined with it. */
export function endGuest(roomId: string, guestId: string) {
  return asHost<void>((options) =>
    v2("DELETE /api/v2/watch-together/rooms/{room_id}/guests/{guest_id}", {
      ...options,
      path: { room_id: roomId, guest_id: guestId },
    }),
  );
}
