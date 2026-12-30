import { render } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import type { DrawnSubtitle } from "@/lib/subtitlePosition";
import { SubtitlePreviewText } from "./SubtitlePreviewText";

afterEach(() => vi.restoreAllMocks());

it("measures heights from edge to edge of the preview, whatever its shape", () => {
  // jsdom lays nothing out: text 100 high in a 400 by 300 box.
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(400);
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(300);
  vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(100);
  const top = vi.spyOn(HTMLElement.prototype, "offsetTop", "get");
  const drawnAt = (offsetTop: number) => {
    top.mockReturnValue(offsetTop);
    let drawn: DrawnSubtitle | undefined;
    render(
      <SubtitlePreviewText
        settings={DEFAULT_SUBTITLE_APPEARANCE}
        lines={["hello"]}
        onMeasure={(update) => (drawn = update(drawn))}
      />,
    );
    return drawn?.height;
  };
  expect([200, 100, 0].map(drawnAt)).toEqual([0, 50, 100]);
});
