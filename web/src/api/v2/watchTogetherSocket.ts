import { randomUUID } from "@/lib/uuid";
import { t } from "@/i18n";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2 } from "./request";

export async function mintRoomSocketTicket(
  roomId: string,
  roomToken: string,
  authority: ProfileRequestContextSnapshot | null = captureProfileRequestContext(),
) {
  const check = () => {
    if (!authority || !isCapturedProfileAuthorityActive(authority))
      throw new StaleApiRequestContextError();
  };
  check();
  // Reconnect may follow ordinary same-session access-token rotation. Keep
  // the original authority fence and room proof, but delegate the current
  // token. The room socket closes when that token expires, so a 401 here is
  // refreshed and retried once instead of ending the party.
  const currentAuthority = captureProfileRequestContext();
  if (!currentAuthority) throw new StaleApiRequestContextError();
  const ticket = await v2("POST /api/v2/watch-together/rooms/{room_id}/ws-ticket", {
    path: { room_id: roomId },
    headers: { "X-Room-Token": roomToken },
    profileContext: currentAuthority,
    signal: AbortSignal.timeout(10_000),
  }).catch((error: unknown) => {
    check();
    throw error;
  });
  check();
  if (ticket.protocol !== "silo.room.v2" || !/^[A-Za-z0-9_-]{43}$/.test(ticket.ticket))
    throw new Error(t("web.common.errors.roomSocketCredentialInvalid"));
  return ticket;
}
export function roomSocketURL(roomId: string) {
  const url = new URL(
    `/api/v2/watch-together/rooms/${encodeURIComponent(roomId)}/ws`,
    window.location.origin,
  );
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  return url.toString();
}

/** A missing reply means the caller has to check the picker. An older
 * server can save a dismissal without sending a receipt. */
export function writePickerVisibility(
  socket: WebSocket,
  type: "hide_together" | "hide_personal",
  contentId: string,
  hidden: boolean,
): Promise<boolean | null> {
  const id = randomUUID();
  return new Promise((resolve) => {
    function finish(result: boolean | null) {
      window.clearTimeout(timer);
      socket.removeEventListener("close", interrupted);
      socket.removeEventListener("message", receive);
      resolve(result);
    }
    const interrupted = () => finish(null);
    function receive(event: MessageEvent) {
      let result;
      try {
        result = JSON.parse(String(event.data));
      } catch {
        return;
      }
      if (
        result?.type === "party_result" &&
        result.request_id === id &&
        result.action === type &&
        typeof result.ok === "boolean"
      )
        finish(result.ok);
    }
    const timer = window.setTimeout(interrupted, 2000);
    socket.addEventListener("close", interrupted);
    socket.addEventListener("message", receive);
    try {
      socket.send(JSON.stringify({ type, content_id: contentId, hidden, request_id: id }));
    } catch {
      finish(false);
    }
  });
}
