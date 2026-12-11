import { expect, it } from "vitest";
import { buildPlaybackHistoryHref } from "./mediaNavigation";

it("opens a series' playback history across its episodes", () => {
  expect(buildPlaybackHistoryHref({ contentId: "series-1", type: "series" })).toBe(
    "/admin/history?series_id=series-1",
  );
});

it.each(["episode", "movie"] as const)("limits %s playback history to that item", (type) => {
  expect(buildPlaybackHistoryHref({ contentId: "item&1", type })).toBe(
    "/admin/history?media_item_id=item%261",
  );
});
