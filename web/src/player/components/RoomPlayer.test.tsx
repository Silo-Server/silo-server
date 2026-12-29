import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { WatchTogetherRoomConnectionResult } from "../hooks/useWatchTogetherRoomConnection";
import { RoomPlayer } from "./RoomPlayer";

vi.mock("@/hooks/queries/items", () => ({ useWatchDetail: () => ({}) }));
vi.mock("@/playback/watchPlaybackContext", () => ({
  useWatchPlaybackController: () => ({ startPlayback: vi.fn() }),
}));

it.each(["lobby", "closed"] as const)(
  "waits through a pending countdown on reload and exits on a confirmed %s state",
  (outcome) => {
    const onExit = vi.fn();
    const player = (
      phase: "lobby" | "playing",
      pending = false,
      closedReason: string | null = null,
    ) => (
      <RoomPlayer
        Player={() => <p>Episode player</p>}
        contentId="episode"
        title="Episode"
        versions={[]}
        subtitles={[]}
        intro={null}
        credits={null}
        seekIntervals={{ back: 10, forward: 30 }}
        onExit={onExit}
        watchTogetherRoomId="room"
        watchTogetherRoomToken="proof"
        watchTogetherConnection={
          {
            connectionState: "connected",
            closedReason,
            room: {
              room_id: "room",
              selected_content_id: "episode",
              selection_revision: 2,
              phase,
              preparation_pending: pending,
            },
          } as WatchTogetherRoomConnectionResult
        }
      />
    );
    const view = render(player("lobby", true));
    expect(onExit).not.toHaveBeenCalled();
    expect(screen.queryByText("Episode player")).not.toBeInTheDocument();

    if (outcome === "closed") {
      view.rerender(player("lobby", true, "closed"));
    } else {
      view.rerender(player("playing"));
      expect(screen.getByText("Episode player")).toBeInTheDocument();
      expect(onExit).not.toHaveBeenCalled();
      view.rerender(player("lobby"));
    }
    expect(onExit).toHaveBeenCalledOnce();
  },
);
