import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import { WatchTogetherPanel } from "./WatchTogetherPanel";

vi.mock("@/hooks/queries/serverConnections", () => ({
  usePublicServerURL: () => ({ data: "https://silo.example.com", isLoading: false }),
}));

afterEach(cleanup);

// A menu portals to the page body, which a fullscreen player hides.
it("offers both invite links inside the panel", () => {
  const onCopyInvite = vi.fn();
  const { container } = render(
    <WatchTogetherPanel
      room={
        {
          code: "KX7Q2M",
          invite_path: "/rooms/join?token=t",
          guest_control_policy: "host_only",
          self_can_manage_room: true,
          member_count: 1,
        } as WatchTogetherRoomSnapshot
      }
      connectionState="connected"
      visible
      onCopyInvite={onCopyInvite}
      onToggleGuestControl={vi.fn()}
      onEndRoom={vi.fn()}
      onStopPlayback={vi.fn()}
    />,
  );
  const copy = (address: string) => {
    fireEvent.click(screen.getByRole("button", { name: "Copy invite link" }));
    fireEvent.click(
      within(container.querySelector<HTMLElement>(".hud-party-panel")!).getByRole("button", {
        name: address,
      }),
    );
  };
  copy("silo.example.com");
  expect(onCopyInvite).toHaveBeenLastCalledWith("https://silo.example.com/rooms/join?token=t");
  copy(window.location.host);
  expect(onCopyInvite).toHaveBeenLastCalledWith(`${window.location.origin}/rooms/join?token=t`);
});
