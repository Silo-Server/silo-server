// @vitest-environment jsdom
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it } from "vitest";

import { ChannelBar } from "./ChannelBar";
import { ChannelOverlay } from "./ChannelOverlay";

const nothing = () => {};
/** The bar of a channel being tuned, then the bar over its picture. */
const bar = (playing: boolean) =>
  playing ? (
    <ChannelOverlay
      visible
      playing
      channel={{ id: "ch-2", name: "Two", favorite: false }}
      onPlayPause={nothing}
      onChannelUp={nothing}
      onChannelDown={nothing}
      listOpen={false}
      onListOpenChange={nothing}
    />
  ) : (
    <ChannelBar onUp={nothing} onDown={nothing} onExit={nothing} />
  );

it("keeps keyboard focus on the same action as one bar takes the place of another", async () => {
  const user = userEvent.setup();
  const view = render(bar(true));
  const next = () => screen.getByRole("button", { name: "Next channel" });
  while (document.activeElement !== next()) await user.tab();
  view.rerender(bar(false));
  expect(next()).toHaveFocus();
  view.rerender(bar(true));
  expect(next()).toHaveFocus();

  // Not for a button that was clicked, though a key has been pressed since.
  await user.click(screen.getByRole("button", { name: "Previous channel" }));
  await user.keyboard("{PageUp}");
  view.rerender(bar(false));
  expect(document.body).toHaveFocus();

  // Nor to a bar that comes after the viewer has turned to something else.
  while (document.activeElement !== next()) await user.tab();
  view.unmount();
  await user.click(document.body);
  render(bar(false));
  expect(document.body).toHaveFocus();
});
