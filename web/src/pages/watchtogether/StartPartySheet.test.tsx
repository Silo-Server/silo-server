import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { makeItemDetail } from "@/pages/ItemDetail/itemDetail.test-support";
import { StartPartySheet, type StartPartyTarget } from "./StartPartySheet";

const room = vi.hoisted(() => ({
  create: vi.fn(async () => ({
    room: {
      room_id: "room-1",
      code: "ABCD",
      invite_path: "/join/ABCD",
      guest_control_policy: "host_only",
    },
    room_access_token: "proof",
  })),
  stage: vi.fn(async () => ({})),
}));

vi.mock("@/hooks/useViewTransition", () => ({ useViewTransitionNavigate: () => vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));
vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingValue: () => ({
    value: "host_only",
    isSuccess: true,
    isFetching: false,
    refetch: vi.fn(),
  }),
}));
vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/api/v2/watchTogetherCreate", () => ({
  captureRoomCreationDraft: () => ({ authority: {}, body: {} }),
}));
vi.mock("@/lib/watchTogether", () => ({ createWatchTogetherRoom: room.create }));
vi.mock("@/api/v2/watchTogetherStage", () => ({ stageRoomItem: room.stage }));
vi.mock("@/lib/watchTogetherActions", () => ({ copyWatchTogetherInvite: vi.fn(async () => {}) }));

afterEach(cleanup);

const series = makeItemDetail("series", { title: "Show" });
const nextUp: StartPartyTarget = { content_id: "episode-s2e3", title: "Episode 3" };

it("holds Create until a series' deferred default episode arrives, then stages it", async () => {
  const sheet = (initialTarget: StartPartyTarget | null, targetLoading: boolean) => (
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={series}
      initialTarget={initialTarget}
      targetLoading={targetLoading}
      seriesId={series.content_id}
    />
  );
  const { rerender } = render(sheet(null, true));
  const create = screen.getByRole("button", { name: "Create party & copy invite" });
  expect(create).toBeDisabled();

  rerender(sheet(nextUp, false));
  await waitFor(() => expect(create).toBeEnabled());
  fireEvent.click(create);

  await waitFor(() =>
    expect(room.stage).toHaveBeenCalledWith(
      "room-1",
      { content_id: nextUp.content_id, library_id: undefined },
      expect.anything(),
    ),
  );
});
