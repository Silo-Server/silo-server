import { describe, expect, it } from "vitest";

import { watchlistAddToast } from "./watchlistTitles";

describe("watchlistAddToast", () => {
  // A library title held only above the viewer's playback quality limit goes
  // onto the library watchlist (item_id set) and is requested too.
  it("reports the request an add of a library title made", () => {
    const toast = watchlistAddToast(
      {
        item_id: "movie:603",
        request: { requestable: false, requested_by_viewer: true, status: "pending" },
      },
      { title: "The Matrix", request: { requestable: true } },
      true,
    );
    expect(toast.title).toBe("Added to your watchlist and requested");
  });

  it("says only added for a library title it did not request", () => {
    const toast = watchlistAddToast(
      { item_id: "movie:603", request: { requestable: false, reason: "already_available" } },
      { title: "The Matrix", request: { requestable: false, reason: "already_available" } },
      true,
    );
    expect(toast).toEqual({ title: "Added to your watchlist" });
  });

  it("says why a library title above the quality limit was not requested", () => {
    const toast = watchlistAddToast(
      { item_id: "movie:603", request: { requestable: false, reason: "quota_exceeded" } },
      { title: "The Matrix", request: { requestable: false, reason: "quota_exceeded" } },
      true,
    );
    expect(toast.description).toBeDefined();
  });

  it("says watchlist requests are off for a library title above the quality limit", () => {
    const toast = watchlistAddToast(
      { item_id: "movie:603", request: { requestable: true } },
      { title: "The Matrix", request: { requestable: true } },
      false,
    );
    expect(toast.description).toBe("It wasn't requested, because watchlist requests are off.");
  });
});
