import { expect, it } from "vitest";
import { buildPlaybackHistoryHref } from "./mediaNavigation";

it("opens a series' playback history across its episodes", () => {
  expect(buildPlaybackHistoryHref({ contentId: "series-1", type: "series" })).toBe(
    "/admin/history?series_id=series-1",
  );
});

it("opens a season's playback history across its episodes", () => {
  expect(buildPlaybackHistoryHref({ contentId: "season-1", type: "season" })).toBe(
    "/admin/history?season_id=season-1",
  );
});

it("limits episode playback history to that episode", () => {
  expect(buildPlaybackHistoryHref({ contentId: "item&1", type: "episode" })).toBe(
    "/admin/history?media_item_id=item%261",
  );
});
