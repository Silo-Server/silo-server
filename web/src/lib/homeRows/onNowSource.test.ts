import { describe, expect, it } from "vitest";

import {
  liveTVHrefOf,
  onNowFilterOf,
  onNowSourceComplete,
  onNowSourceOf,
  withOnNowSource,
} from "./onNowSource";

describe("an On Now row's source", () => {
  it("reads favorites where the config names no source, and keeps only what its source takes", () => {
    expect(onNowSourceOf({})).toEqual({ source: "favorites" });
    expect(onNowSourceOf({ source: "group", group: "News", collection_id: "col-1" })).toEqual({
      source: "group",
      group: "News",
    });
  });

  it("lets go of the collection when it changes to a group, and keeps the row's other keys", () => {
    const collection = { source: "collection", collection_id: "col-1", other: 1 };
    expect(withOnNowSource(collection, { source: "group" })).toEqual({ source: "group", other: 1 });
  });

  it("is complete once a collection or a group is picked for those sources", () => {
    expect(onNowSourceComplete({ source: "favorites" })).toBe(true);
    expect(onNowSourceComplete({ source: "collection" })).toBe(false);
    expect(onNowSourceComplete({ source: "collection", collection_id: "col-1" })).toBe(true);
    expect(onNowSourceComplete({ source: "group", group: "  " })).toBe(false);
  });

  it("reads On Now with the same filter, and See all opens Live on it", () => {
    expect(onNowFilterOf({ source: "favorites" })).toEqual({ favoritesOnly: true });
    expect(onNowFilterOf({ source: "collection", collection_id: "col-1" })).toEqual({
      collectionId: "col-1",
    });
    expect(liveTVHrefOf({ source: "collection", collection_id: "col-1" })).toBe(
      "/live?view=on-now&collection=col-1",
    );
  });
});
