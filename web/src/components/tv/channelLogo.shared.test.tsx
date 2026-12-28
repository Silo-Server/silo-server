// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { imageIdentity } from "@/hooks/useImageLoaded";
import { logoPalette, onLogoPalette, resetLogoPalettesForTests } from "@/lib/tv/channelLogo";

import { ProgramArtwork } from "./ProgramArtwork";

/** A canvas that reads every logo as a green mark on clear ground (mid in tone: no plate of its own). */
let canvases = 0;
const context = {
  clearRect: vi.fn(),
  drawImage: vi.fn(),
  getImageData: () => {
    const data = new Uint8ClampedArray(16 * 16 * 4);
    for (let i = 0; i < 160; i++) data.set([30, 160, 90, 255], i * 4);
    return { data };
  },
};
beforeEach(() => {
  resetLogoPalettesForTests();
  canvases = 0;
  context.clearRect.mockClear();
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(() => {
    canvases += 1;
    return context as never;
  });
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const wash = () => screen.getByTestId("artwork-channel-fallback");

describe("a logo's colour, read once and shared", () => {
  it("tints the plate, and leaves the logo's own tile its ground", () => {
    render(
      <ProgramArtwork
        summary={undefined}
        channel={{ name: "Garden Channel", logo_url: "/logos/g.png" }}
      />,
    );
    fireEvent.load(wash().querySelector("img")!);
    expect(wash().style.getPropertyValue("--channel-wash")).toBe("rgb(30 160 90)");
    // The tile inside reads `--channel-tile`: set here, a logo would sit on a tile of its own colour.
    expect(wash().style.getPropertyValue("--channel-tile")).toBe("");
    expect(wash().style.getPropertyValue("--channel-accent")).toBe("");
  });

  it("tints the plate that stands in for a picture that failed to load, too", () => {
    const { container } = render(
      <ProgramArtwork
        summary={{ backdrop_url: "/art/gone.jpg" } as never}
        channel={{ name: "Garden Channel", logo_url: "/logos/g.png" }}
      />,
    );
    fireEvent.error(container.querySelector('img[src="/art/gone.jpg"]')!);
    fireEvent.load(wash().querySelector("img")!);
    expect(wash().style.getPropertyValue("--channel-wash")).toBe("rgb(30 160 90)");
  });

  it("tells only the tiles of the logo that loaded, and reads every logo with one canvas", () => {
    const heard: string[] = [];
    const one = imageIdentity("/logos/one.png");
    const two = imageIdentity("/logos/two.png");
    const offOne = onLogoPalette(one, () => heard.push("one"));
    onLogoPalette(two, () => heard.push("two"));
    const img = document.createElement("img");
    logoPalette(img, one);
    expect(heard).toEqual(["one"]);
    logoPalette(img, two);
    logoPalette(img, one);
    logoPalette(img, imageIdentity("/logos/three.png"));
    expect(heard).toEqual(["one", "two"]);
    expect(canvases).toBe(1);
    expect(context.clearRect).toHaveBeenCalledTimes(3);
    offOne();
  });

  it("reads the next logo with a fresh canvas after one that could not be read", () => {
    const img = document.createElement("img");
    const read = vi.spyOn(context, "getImageData");
    // A logo from another origin: drawing it taints the canvas, and reading it throws.
    read.mockImplementationOnce(() => {
      throw new DOMException("tainted", "SecurityError");
    });
    expect(logoPalette(img, imageIdentity("/elsewhere/logo.png"))).toEqual({
      tone: null,
      color: null,
    });
    expect(canvases).toBe(1);
    // A tainted canvas stays tainted: the next logo is read on another.
    expect(logoPalette(img, imageIdentity("/logos/own.png")).color).toBe("rgb(30 160 90)");
    expect(canvases).toBe(2);
  });

  it("is not asked for where the plate is not drawn or has a colour of its own", () => {
    render(
      <ProgramArtwork
        summary={{ backdrop_url: "/art/b.jpg" } as never}
        channel={{ name: "Garden Channel", logo_url: "/logos/g.png" }}
      />,
    );
    // The plate stands under the picture only until it has loaded.
    fireEvent.load(screen.getByTestId("artwork-image"));
    expect(screen.queryByTestId("artwork-channel-fallback")).toBeNull();
    cleanup();
    render(
      <ProgramArtwork
        summary={undefined}
        channel={{ name: "Garden Channel", logo_url: "/logos/g.png", color: "teal" }}
      />,
    );
    fireEvent.load(wash().querySelector("img")!);
    expect(wash().style.getPropertyValue("--channel-wash")).toBe("");
    expect(wash()).toHaveAttribute("data-channel-color", "teal");
  });
});
