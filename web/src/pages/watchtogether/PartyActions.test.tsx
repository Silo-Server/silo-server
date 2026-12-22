import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { PartyCountdown } from "@/components/watchtogether/PartyCountdown";
import type { WatchTogetherRoomConnectionResult } from "@/player/hooks/useWatchTogetherRoomConnection";

afterEach(cleanup);
it("requests cancellation before changing the title and waits for lobby confirmation", () => {
  const send = vi.fn(() => ({ ok: true }));
  const change = vi.fn(),
    exit = vi.fn();
  const transition = {
    transition_id: "t",
    starts_at: new Date(Date.now() + 10000).toISOString(),
    ready_count: 1,
    participant_count: 2,
  };
  const connection = {
    room: { self_can_manage_room: true },
    connectionState: "connected",
    serverTimeOffsetMs: 0,
    sendRoomMessage: send,
  } as unknown as WatchTogetherRoomConnectionResult;
  render(
    <PartyCountdown
      title="E2"
      transition={transition}
      connection={connection}
      onExit={exit}
      onChangeTitle={change}
    />,
  );
  const button = screen.getByRole("button", { name: "Change what's up next" });
  send.mockReturnValueOnce({ ok: false });
  fireEvent.click(button);
  expect(change).not.toHaveBeenCalled();
  fireEvent.click(button);
  expect(send).toHaveBeenLastCalledWith({
    type: "advance_action",
    transition_id: "t",
    action: "cancel",
  });
  expect(change).toHaveBeenCalledTimes(1);
  expect(exit).not.toHaveBeenCalled();
});
