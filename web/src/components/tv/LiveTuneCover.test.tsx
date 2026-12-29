// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { LiveTuneCover } from "./LiveTuneCover";

const frame = { current: null as HTMLCanvasElement | null };
vi.mock("@/lib/tv/lastFrame", () => ({ recentFrame: () => frame.current }));

afterEach(() => {
  cleanup();
  frame.current = null;
});

const channel = { name: "News One", number: "7", color: "teal" as const };

describe("the live channel cover", () => {
  it("loads a zap over the last channel's picture, and a first tune over the channel's own color", () => {
    const drawn = vi.fn();
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue({
      drawImage: drawn,
    } as never);
    frame.current = document.createElement("canvas");
    render(<LiveTuneCover channel={channel} timeZone="UTC" status="Tuning…" />);
    expect(screen.getByTestId("live-cover-frame")).toBeVisible();
    expect(drawn).toHaveBeenCalledWith(frame.current, 0, 0);
    cleanup();

    frame.current = null;
    render(<LiveTuneCover channel={channel} timeZone="UTC" status="Tuning…" />);
    expect(screen.getByTestId("live-cover-frame")).not.toBeVisible();
    expect(screen.getByTestId("live-cover")).toHaveAttribute("data-channel-color", "teal");
  });
});
