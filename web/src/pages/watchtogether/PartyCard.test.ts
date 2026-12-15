import { expect, it, vi } from "vitest";
import { resolvePartyCard } from "./room/resolvePartyCard";
const load = vi.hoisted(() => vi.fn());
vi.mock("@/hooks/queries/catalogRead", () => ({ fetchCatalogItemDetail: load }));
vi.mock("@/lib/watchTogether", () => ({
  getWatchTogetherRoomPicker: async () => ({
    shared_history: [{ item: { series_id: "series", content_id: "e2" } }],
  }),
}));
const live = {
  room_id: "room",
  token: "proof",
  role: "host",
  code: "ROOM",
  selection_mode: "host_pick",
  phase: "lobby",
} as const;
it("prefers the room episode on a series card and keeps the explicit episode and library on an episode card", async () => {
  load.mockImplementation(async (id: string) =>
    id === "series"
      ? { type: "series", content_id: id, play_content_id: "e5" }
      : {
          type: "episode",
          content_id: id,
          title: "Episode",
          series_title: "Example",
          season_number: 1,
          episode_number: 2,
        },
  );
  expect(await resolvePartyCard(live, "series", 7)).toMatchObject({
    content_id: "e2",
    library_id: 7,
    content_type: "episode",
  });
  expect(await resolvePartyCard(live, "e4", 7)).toMatchObject({
    content_id: "e4",
    library_id: 7,
    content_type: "episode",
  });
  expect(load).toHaveBeenCalledWith("e2", 7);
});
it("refuses a series with no playable target", async () => {
  load.mockResolvedValue({ content_id: "missing", type: "series" });
  expect(await resolvePartyCard(live, "missing")).toBeNull();
});
