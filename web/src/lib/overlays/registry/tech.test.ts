import { describe, expect, it } from "vitest";

import { formatOverlayLines } from "./tech";

describe("formatOverlayLines", () => {
  it("splits resolution_hdr into resolution and compact HDR lines", () => {
    expect(formatOverlayLines("resolution_hdr", { resolution: "2160p", hdr: "DV HDR10" })).toEqual([
      "4K",
      "DV",
    ]);
    expect(formatOverlayLines("resolution_hdr", { resolution: "2160p" })).toEqual(["4K"]);
    expect(formatOverlayLines("resolution_hdr", { hdr: "HDR10" })).toEqual([]);
  });

  it("keeps audio intact on its own line in resolution_hdr_audio", () => {
    expect(
      formatOverlayLines("resolution_hdr_audio", {
        resolution: "2160p",
        hdr: "HDR10+",
        audio: "Atmos",
      }),
    ).toEqual(["4K HDR10+", "Atmos"]);
    expect(
      formatOverlayLines("resolution_hdr_audio", {
        resolution: "2160p",
        audio: "Dolby Atmos",
      }),
    ).toEqual(["4K", "Dolby Atmos"]);
    expect(
      formatOverlayLines("resolution_hdr_audio", {
        resolution: "2160p",
        hdr: "HDR10+",
      }),
    ).toEqual(["4K", "HDR10+"]);
    expect(formatOverlayLines("resolution_hdr_audio", { audio: "Atmos" })).toEqual(["Atmos"]);
  });

  it("returns empty for non-combined overlays", () => {
    expect(formatOverlayLines("resolution", { resolution: "2160p" })).toEqual([]);
    expect(formatOverlayLines("audio", { audio: "Atmos" })).toEqual([]);
  });
});
