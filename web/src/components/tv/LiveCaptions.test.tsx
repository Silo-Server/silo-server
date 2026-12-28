// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { DEFAULT_SUBTITLE_APPEARANCE, type SubtitleAppearance } from "@/lib/subtitleAppearance";
import { captionScreen, NO_CAPTIONS } from "@/lib/tv/liveCaptions";

import { LiveCaptions } from "./LiveCaptions";

const profile = vi.hoisted(() => ({ appearance: null as unknown, reads: 0 }));
vi.mock("@/hooks/queries/subtitleAppearance", () => ({
  useSubtitleAppearanceSetting: () => {
    profile.reads += 1;
    return { appearance: profile.appearance };
  },
}));

afterEach(cleanup);

const rollUp = captionScreen([
  { text: ">> GOOD EVENING.", line: 14, position: 10 },
  { text: "- The ferry is late.", line: 15, position: 30 },
]);
function draw(appearance: Partial<SubtitleAppearance>, shown = rollUp, lifted = false) {
  profile.appearance = { ...DEFAULT_SUBTITLE_APPEARANCE, ...appearance };
  profile.reads = 0;
  render(
    <LiveCaptions
      screen={shown}
      containerRef={{ current: null }}
      videoRef={{ current: null }}
      lifted={lifted}
    />,
  );
  const block = screen.queryByTestId("live-captions");
  return { block, rows: block ? [...block.querySelectorAll("span")] : [] };
}

describe("a live channel's captions on the page", () => {
  it("take the profile's subtitle appearance: font, size, color, background", () => {
    const { rows } = draw({
      fontFamily: "serif",
      fontSize: "xlarge",
      fontColor: "#ffff00",
      textOpacity: 100,
      backgroundStyle: "box",
      backgroundColor: "#000080",
      backgroundOpacity: 50,
    });
    expect(rows.map((row) => row.textContent)).toEqual([
      ">> GOOD EVENING.",
      "- The ferry is late.",
    ]);
    for (const row of rows) {
      expect(row.style.fontFamily).toBe('"Noto Naskh Arabic", serif');
      expect(row.style.color).toBe("rgb(255, 255, 0)");
      expect(row.style.backgroundColor).toBe("rgba(0, 0, 128, 0.5)");
    }
    // Larger than the default size's, by the same scale a library title's subtitles use.
    const large = Number.parseInt(rows[0]!.style.fontSize);
    cleanup();
    const small = Number.parseInt(draw({ fontSize: "small" }).rows[0]!.style.fontSize);
    expect(large).toBeGreaterThan(small);
  });

  it("take the profile's edge: an outline or a shadow in place of a box", () => {
    const outlined = draw({ backgroundStyle: "outline", textOutlineColor: "#ff0000" }).rows[0]!;
    expect(outlined.style.backgroundColor).toBe("");
    expect(outlined.style.textShadow).not.toBe("");
    cleanup();
    const plain = draw({ backgroundStyle: "none", textOutline: false }).rows[0]!;
    expect(plain.style.textShadow).toBe("");
    expect(plain.style.backgroundColor).toBe("");
  });

  it("stand where the profile puts subtitles, and keep each row's start", () => {
    const bottom = draw({ position: "bottom" });
    expect(bottom.block).toHaveAttribute("data-anchor", "bottom");
    // One block read left to right, the second speaker's line set in as it was sent.
    expect(bottom.rows[0]!.style.marginInlineStart).toBe("");
    expect(bottom.rows[1]!.style.marginInlineStart).toBe("8ch");
    expect(bottom.rows[0]!.parentElement).toHaveAttribute("dir", "ltr");
    cleanup();
    expect(draw({ position: "top" }).block).toHaveAttribute("data-anchor", "top");
  });

  it("leave captions the broadcaster put at the top of the picture at the top", () => {
    const top = captionScreen([{ text: "[APPLAUSE]", line: 2, position: 10 }]);
    const { block } = draw({ position: "bottom" }, top, true);
    expect(block).toHaveAttribute("data-anchor", "top");
    // And they are not moved for the controls, which are at the foot.
    expect(block!.style.transform).toBe("");
  });

  it("put top captions on the picture, not in the bar above it, in a tall player", () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        disconnect() {}
      },
    );
    const player = document.createElement("div");
    Object.defineProperties(player, {
      clientWidth: { value: 390 },
      clientHeight: { value: 844 },
    });
    const video = document.createElement("video");
    Object.defineProperties(video, { videoWidth: { value: 1280 }, videoHeight: { value: 720 } });
    profile.appearance = DEFAULT_SUBTITLE_APPEARANCE;
    render(
      <LiveCaptions
        screen={captionScreen([{ text: "[APPLAUSE]", line: 2, position: 10 }])}
        containerRef={{ current: player }}
        videoRef={{ current: video }}
        lifted={false}
      />,
    );
    // A 16:9 picture 390 wide is about 219 tall, so it starts about 312 down.
    const top = Number.parseFloat(screen.getByTestId("live-captions").style.top);
    expect(top).toBeGreaterThan(312);
    expect(top).toBeLessThan(400);
    vi.unstubAllGlobals();
  });

  it("stand clear of the controls while those are up", () => {
    expect(draw({}, rollUp, true).block!.style.bottom).toContain("--live-hud-height");
    cleanup();
    expect(draw({}, rollUp, false).block!.style.bottom).toBe("7%");
  });

  it("draw nothing, and read nothing of the profile, while there is no caption", () => {
    const { block } = draw({}, NO_CAPTIONS);
    expect(block).toBeNull();
    expect(profile.reads).toBe(0);
  });
});
