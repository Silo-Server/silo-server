import { expect, it } from "vitest";
import { renderHook } from "@testing-library/react";
import type { WatchTogetherRoomSnapshot, PartyActivity } from "@/lib/watchTogether";
import { useActivityFeed } from "./useActivityFeed";

it("uses the committed action once and ignores automatic pauses while playback is coordinated", () => {
  const room = {
    room_id: "r",
    phase: "playing",
    playback_state: "playing",
    guest_control_policy: "guest_play_pause",
    members: [],
  } as unknown as WatchTogetherRoomSnapshot;
  const event: PartyActivity = {
    event_id: "one",
    receivedAt: 1300,
    action: "pause",
    actor_name: "Maya",
  };
  const { result, rerender } = renderHook(
    ({ snapshot, activities }) =>
      useActivityFeed(snapshot, [], "connected", () => 1400, true, activities),
    { initialProps: { snapshot: room, activities: [] as PartyActivity[] } },
  );
  rerender({ snapshot: { ...room, playback_state: "paused" }, activities: [event] });
  expect(result.current).toEqual([expect.objectContaining({ activity: event, at: 1300 })]);
  rerender({ snapshot: { ...room, guests_can_seek: true }, activities: [event] });
  expect(result.current.map((e) => e.kind)).toEqual(["policy", "room_action"]);
});
