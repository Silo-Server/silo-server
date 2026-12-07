import { renderHook, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { DEFAULT_SUBTITLE_BRIGHTNESS } from "@/lib/subtitleBrightness";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { v2Problem } from "@/api/v2/problems.test-support";
import { type StoredSettingRow } from "@/lib/settingsResolve";
import { ProfileDefaultOverrideClearError } from "./profileDefaults";
import { createHarness, fakeSettingsServer } from "./settingsServer.test-support";
import { useSubtitleBrightnessSetting } from "./subtitleBrightness";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const profile = {
  key: KEY,
  scope: "profile",
  profileId: "profile-1",
  value: { sdr: 35, hdr: 60, dolbyVision: 45 },
} satisfies StoredSettingRow;
const override = {
  ...profile,
  scope: "profile_device",
  deviceId: "device-1",
  value: { sdr: 70, hdr: 90, dolbyVision: 95 },
} satisfies StoredSettingRow;

describe("useSubtitleBrightnessSetting", () => {
  beforeEach(() => v2Mock.mockReset());

  it("never reads or writes brightness on revision 31", async () => {
    fakeSettingsServer(v2Mock, KEY, [], 31);
    const { wrapper, queryClient } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });

    await waitFor(() => expect(queryClient.isFetching()).toBe(0));
    expect(result.current.isSupported).toBe(false);
    expect(result.current.brightness).toEqual(DEFAULT_SUBTITLE_BRIGHTNESS);
    await expect(result.current.save({ sdr: 20 })).rejects.toThrow();
    await expect(result.current.reset()).rejects.toThrow();
    expect(v2Mock.mock.calls).toEqual([["GET /api/v2/settings/contract/capabilities"]]);
  });

  it("reads and saves brightness on revision 32", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile], 32);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });

    await waitFor(() => expect(result.current.brightness).toEqual(profile.value));
    expect(result.current.isSupported).toBe(true);

    await result.current.save({ dolbyVision: 30 });

    expect(rows).toEqual([{ ...profile, value: { ...profile.value, dolbyVision: 30 } }]);
    expect(v2Mock).not.toHaveBeenCalledWith("GET /api/v2/settings/values", expect.anything());
  });

  it("displays the override and preserves the profile's untouched HDR and DV values on save", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile, override], 32);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });

    await waitFor(() => expect(result.current.brightness).toEqual(override.value));

    await result.current.save({ sdr: 25 });

    expect(v2Mock).toHaveBeenCalledWith("GET /api/v2/settings/values", {
      query: expect.objectContaining({ scope: "profile", keys: [KEY] }),
    });
    expect(rows).toEqual([{ ...profile, value: { ...profile.value, sdr: 25 } }]);
    await waitFor(() =>
      expect(result.current.brightness).toEqual({ sdr: 25, hdr: 60, dolbyVision: 45 }),
    );
  });

  it("reports the failed clear after the profile save lands", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile, override], 32);
    const server = v2Mock.getMockImplementation()!;
    const failure = v2Problem(403, "forbidden", "The device row could not be cleared");
    v2Mock.mockImplementation((operation, options) =>
      String(operation).startsWith("DELETE ")
        ? Promise.reject(failure)
        : server(operation, options),
    );
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });

    await waitFor(() => expect(result.current.brightness).toEqual(override.value));
    await expect(result.current.save({ sdr: 25 })).rejects.toBeInstanceOf(
      ProfileDefaultOverrideClearError,
    );

    expect(rows).toEqual([{ ...profile, value: { ...profile.value, sdr: 25 } }, override]);
    expect(result.current.brightness).toEqual(override.value);
  });
});
