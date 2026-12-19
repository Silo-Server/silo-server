import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS, SETTINGS_REVISION } from "@/lib/settingsContract";
import { useSubtitleDelay } from "./useSubtitleDelay";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));

describe("useSubtitleDelay", () => {
  beforeEach(() => {
    v2Mock.mockReset();
  });

  it("drops a pending delay flush on unmount when the active profile has changed", async () => {
    const key = SETTING_KEYS.PLAYER_SUBTITLE_SYNC_MS;
    const rows = fakeSettingsServer(
      v2Mock,
      key,
      [{ key, scope: "profile_device", profileId: "profile-1", deviceId: "device-1", value: 300 }],
      SETTINGS_REVISION,
    );
    const { wrapper } = createHarness();
    const { result, unmount } = renderHook(() => useSubtitleDelay(), { wrapper });
    await waitFor(() => expect(result.current[0]).toBe(300));

    act(() => {
      result.current[1](500);
    });
    // Profile switches update storage synchronously before React unmounts the player.
    setProfileId("profile-2");
    unmount();

    await new Promise((resolve) => setTimeout(resolve, 0));
    const writes = v2Mock.mock.calls.filter(([operation]) =>
      /^(PUT|DELETE) /.test(String(operation)),
    );
    expect(writes).toEqual([]);
    expect(rows).toEqual([expect.objectContaining({ scope: "profile_device", value: 300 })]);
  });
});
