// @vitest-environment jsdom
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { GuideColorBy } from "@/lib/tv/guideColor";

import { GuideDisplayControls } from "./GuideDisplayControls";

afterEach(cleanup);

async function openMenu(colorBy: GuideColorBy) {
  const onColorBy = vi.fn();
  const onCompact = vi.fn();
  render(
    <GuideDisplayControls
      compact={false}
      onCompact={onCompact}
      colorBy={colorBy}
      onColorBy={onColorBy}
    />,
  );
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Color by" }));
  return { user, onColorBy, onCompact, menu: within(await screen.findByRole("menu")) };
}

describe("the guide's display controls", () => {
  it("offer Type, Channel and None, with the one in use checked, and report a choice", async () => {
    const { user, menu, onColorBy } = await openMenu("channel");
    expect(menu.getAllByRole("menuitemradio").map((item) => item.textContent)).toEqual([
      "Type",
      "Channel",
      "None",
    ]);
    expect(menu.getByRole("menuitemradio", { name: "Channel" })).toBeChecked();
    await user.click(menu.getByRole("menuitemradio", { name: "Type" }));
    expect(onColorBy).toHaveBeenCalledWith("type");
  });

  it("name each kind beside its color when tinted by type, and only then", async () => {
    const byType = await openMenu("type");
    const legend = within(byType.menu.getByRole("list", { name: "What the colors mean" }));
    const items = legend.getAllByRole("listitem");
    expect(items.map((item) => item.textContent)).toEqual([
      "Movie",
      "Series",
      "Sports",
      "News",
      "Kids",
      "Music",
      "Documentary",
      "Shopping",
    ]);
    // Each name carries its kind, which is what the swatch beside it is colored by.
    expect(items.map((item) => item.dataset.kind)).toEqual([
      "movie",
      "series",
      "sports",
      "news",
      "kids",
      "music",
      "documentary",
      "shopping",
    ]);
    cleanup();
    const byChannel = await openMenu("channel");
    expect(byChannel.menu.queryByRole("list")).toBeNull();
  });

  it("still switch the rows between roomy and compact", async () => {
    const onCompact = vi.fn();
    render(
      <GuideDisplayControls compact onCompact={onCompact} colorBy="type" onColorBy={() => {}} />,
    );
    const rows = screen.getByRole("button", { name: "Compact rows" });
    expect(rows).toHaveAttribute("aria-pressed", "true");
    await userEvent.setup().click(rows);
    expect(onCompact).toHaveBeenCalledWith(false);
  });
});
