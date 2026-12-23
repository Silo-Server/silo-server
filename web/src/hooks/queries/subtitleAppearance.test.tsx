import { describe, expect, it, vi, beforeEach } from "vitest";
import { renderHook, waitFor } from "@testing-library/react";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { type StoredSettingRow } from "@/lib/settingsResolve";
import { useSubtitleAppearanceSetting } from "./subtitleAppearance";
import { createHarness, fakeSettingsServer as fakeServer } from "./settingsServer.test-support";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;

const fakeSettingsServer = (initial?: StoredSettingRow[]) => fakeServer(v2Mock, KEY, initial);

const XLARGE = { ...DEFAULT_SUBTITLE_APPEARANCE, fontSize: "xlarge" as const };

describe("useSubtitleAppearanceSetting", () => {
  beforeEach(() => {
    v2Mock.mockReset();
  });

  it("clears this browser's row so a save from an older per-device build stops winning", async () => {
    const rows = fakeSettingsServer([
      {
        key: KEY,
        scope: "profile_device",
        profileId: "profile-1",
        deviceId: "device-1",
        value: { ...DEFAULT_SUBTITLE_APPEARANCE, fontSize: "small" },
      },
    ]);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleAppearanceSetting(), { wrapper });
    await waitFor(() => expect(result.current.appearance.fontSize).toBe("small"));

    await result.current.save(XLARGE);

    expect(rows).toEqual([expect.objectContaining({ scope: "profile", value: XLARGE })]);
    await waitFor(() => expect(result.current.appearance.fontSize).toBe("xlarge"));
  });
});
