import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  setAccessToken,
  setProfileId,
  setProfileToken,
  setRefreshToken,
  StaleApiRequestContextError,
} from "@/api/client";
import {
  mintPlaybackControlSocketTicket,
  PLAYBACK_CONTROL_SOCKET_PROTOCOL,
} from "./playbackControlSocket";
import { stubPendingFetch } from "./pendingFetch.test-support";

const ticket = "b".repeat(43);
function response(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": status >= 400 ? "application/problem+json" : "application/json" },
  });
}
const okTicket = {
  ticket,
  expires_in: 30,
  max_connection_seconds: 14400,
  protocol: PLAYBACK_CONTROL_SOCKET_PROTOCOL,
};

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setRefreshToken("refresh");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => vi.unstubAllGlobals());

it("refuses a delayed credential after the profile changes underneath the mint", async () => {
  const { finish } = stubPendingFetch();
  const pending = mintPlaybackControlSocketTicket("s-1", "inst-1");
  setProfileId("someone-else");
  finish(response(okTicket));
  await expect(pending).rejects.toBeInstanceOf(StaleApiRequestContextError);
});
