// @vitest-environment jsdom
import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { TVProgram } from "@/api/v2/tv";
import { ChannelHud } from "./ChannelHud";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const program = (title: string, start: string, end: string): TVProgram => ({
  id: title,
  channel_id: "ch-1",
  title,
  start_at: start,
  end_at: end,
  categories: [],
  is_live: false,
  is_new: false,
});

const follows = (a: Node, b: Node) =>
  Boolean(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);

describe("the channel's head of the live controls", () => {
  it("leads with what is on, names the channel by logo, number and name above it, and puts what follows under it, smaller", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-01-02T18:44:00.000Z"));
    render(
      <ChannelHud
        channel={{ name: "Two", number: "1002.5", logo_url: "/logos/two.png" }}
        program={program("Red Mesa", "2026-01-02T18:30:00.000Z", "2026-01-02T19:16:00.000Z")}
        next={{
          program: program("The Late Film", "2026-01-02T19:16:00.000Z", "2026-01-02T21:00:00.000Z"),
          startMs: Date.parse("2026-01-02T19:16:00.000Z"),
        }}
        timeZone="UTC"
      />,
    );
    const hud = within(screen.getByTestId("channel-hud"));
    // The one heading is the program: the channel and what follows are not.
    const heading = hud.getByRole("heading");
    expect(heading).toHaveAccessibleName("Red Mesa");
    expect(hud.getAllByRole("heading")).toHaveLength(1);

    const number = hud.getByText("1002.5");
    const name = hud.getByText("Two");
    expect(follows(number, name)).toBe(true);
    expect(follows(name, heading)).toBe(true);
    // The logo is drawn beside the name.
    expect(
      screen.getByTestId("channel-hud").querySelector('img[src="/logos/two.png"]'),
    ).not.toBeNull();

    const times = hud.getByText(/6:30 PM – 7:16 PM/);
    expect(follows(heading, times)).toBe(true);
    expect(hud.getByText("32m left")).toBeInTheDocument();

    const upNext = hud.getByText("Up next").closest("p")!;
    expect(follows(times, upNext)).toBe(true);
    expect(upNext).toHaveTextContent(/Up next\s*7:16 PM\s*The Late Film/);
  });
});
