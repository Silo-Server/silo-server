import { describe, expect, it } from "vitest";
import capabilitiesFixture from "../../../contracts/api/v2/fixtures/get_image_capabilities_ok.json";
import {
  artworkWidthQuery,
  MAX_ARTWORK_DPR,
  surfaceWidths,
  type ArtworkLadders,
} from "./artworkWidths";

const ladders: ArtworkLadders = {
  slot_width_params: capabilitiesFixture.slot_width_params,
  widths: capabilitiesFixture.widths,
};

describe("artworkWidthQuery", () => {
  it("omits width parameters when server capabilities are absent", () => {
    expect(artworkWidthQuery({ poster: 180, backdrop: 1920 }, null, 2)).toEqual({});
    expect(artworkWidthQuery({ poster: 180, backdrop: 1920 }, undefined, 2)).toEqual({});
  });

  it("caps 2x desktop and 5K hero backdrops at the top cached w2560 rung", () => {
    for (const width of [1680, 1728, 1920, 2560]) {
      const hero = artworkWidthQuery(
        surfaceWidths("hero", { width, height: 1080 }, "standard"),
        ladders,
        2,
      );
      expect(hero.backdrop_width).toBe(ladders.widths.backdrop!.large);
      expect(hero.backdrop_width).toBe(2560);
    }
  });

  it("clamps 3x phone DPR so poster cards stay on w500 instead of jumping to w1000", () => {
    expect(MAX_ARTWORK_DPR).toBe(2);
    const grid = artworkWidthQuery(
      surfaceWidths("grid", { width: 390, height: 844 }, "large"),
      ladders,
      3,
    );
    const row = artworkWidthQuery(
      surfaceWidths("row", { width: 390, height: 844 }, "large"),
      ladders,
      3,
    );
    expect(grid.poster_width).toBeLessThanOrEqual(ladders.widths.poster!.medium);
    expect(row.poster_width).toBeLessThanOrEqual(ladders.widths.poster!.medium);
  });

  it("sizes GlobalSearch thumbnails onto the smallest w300 poster and photo rungs", () => {
    const query = artworkWidthQuery(
      surfaceWidths("searchThumb", { width: 1440, height: 900 }, "standard"),
      ladders,
      3,
    );
    expect(query.poster_width).toBeLessThanOrEqual(ladders.widths.poster!.small);
    expect(query.photo_width).toBeLessThanOrEqual(ladders.widths.profile!.small);
  });
});
