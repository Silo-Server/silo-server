import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { captureRoomCreationDraft, createRoom } from "./watchTogetherCreate";
function response(id: string) {
  return new Response(
    JSON.stringify({
      room: {
        room_id: id,
        phase: "lobby",
        playback_state: "idle",
        selection_mode: "host_pick",
        selection_revision: 0,
        code: "retained",
        guest_control_policy: "host_only",
        is_paused: true,
        anchor_position_seconds: 0,
        anchor_updated_at: "2026-01-01T00:00:00Z",
        generation: 1,
        member_count: 0,
        host_connected: false,
        self_role: "host",
        self_can_control_transport: true,
        self_can_manage_room: true,
        self_ignore_wait: false,
      },
      room_access_token: "proof",
    }),
    { status: 201, headers: { "Content-Type": "application/json" } },
  );
}
beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("login");
  setProfileId("host");
  setProfileToken(null);
});
afterEach(() => {
  vi.unstubAllGlobals();
});
it("retains fallback UUID and mode across an uncertain explicit retry", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: (a: Uint8Array) => {
      a.forEach((_, i) => (a[i] = i));
      return a;
    },
  });
  const draft = captureRoomCreationDraft("vote");
  expect(draft.body.room_id).toBe("00010203-0405-4607-8809-0a0b0c0d0e0f");
  const fetch = vi
    .fn()
    .mockRejectedValueOnce(new Error("uncertain"))
    .mockResolvedValueOnce(response(draft.body.room_id));
  vi.stubGlobal("fetch", fetch);
  await expect(createRoom(draft)).rejects.toThrow("uncertain");
  await createRoom(draft);
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(fetch.mock.calls[0]![0]).toBe("/api/v2/watch-together/rooms");
  expect(fetch.mock.calls[0]![1].body).toBe(fetch.mock.calls[1]![1].body);
  expect(JSON.parse(fetch.mock.calls[0]![1].body)).toEqual(draft.body);
});
