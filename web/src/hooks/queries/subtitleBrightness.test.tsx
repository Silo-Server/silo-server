import { renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { v2Problem } from "@/api/v2/problems.test-support";
import { type StoredSettingRow } from "@/lib/settingsResolve";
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

function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

describe("useSubtitleBrightnessSetting", () => {
  beforeEach(() => {
    v2Mock.mockReset();
    setAccessToken("account-token");
    setProfileId("profile-1");
  });

  afterEach(() => {
    setAccessToken(null);
    setProfileId(null);
  });

  it("preserves another client's change made after the editor loaded", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile], 32);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });
    await waitFor(() => expect(result.current.brightness).toEqual(profile.value));

    const updated = { ...profile.value, hdr: 80 };
    rows[0] = { ...profile, value: updated };
    await result.current.save({ sdr: 25 });

    expect(rows).toEqual([{ ...profile, value: { ...updated, sdr: 25 } }]);
  });

  it("leaves stored brightness alone if the read before saving fails", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile], 32);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });
    await waitFor(() => expect(result.current.isReady).toBe(true));
    const failure = v2Problem(503, "service_unavailable", "Brightness could not be read");
    v2Mock.mockRejectedValue(failure);

    await expect(result.current.save({ sdr: 25 })).rejects.toBe(failure);

    expect(rows).toEqual([profile]);
    expect(v2Mock).not.toHaveBeenCalledWith("PUT /api/v2/settings/values/{key}", expect.anything());
  });

  it("merges overlapping edits from two editors against the last saved value", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile], 32);
    const server = v2Mock.getMockImplementation()!;
    const firstWrite = deferred();
    const enteredWrite = deferred();
    v2Mock.mockImplementation(async (operation, options) => {
      if (operation === "PUT /api/v2/settings/values/{key}" && options.body.value.sdr === 25) {
        enteredWrite.resolve();
        await firstWrite.promise;
      }
      return server(operation, options);
    });
    const { wrapper } = createHarness();
    const { result } = renderHook(
      () => ({ player: useSubtitleBrightnessSetting(), settings: useSubtitleBrightnessSetting() }),
      { wrapper },
    );
    await waitFor(() => expect(result.current.player.isReady).toBe(true));

    const first = result.current.player.save({ sdr: 25 });
    await enteredWrite.promise;
    const second = result.current.settings.save({ hdr: 50 });
    firstWrite.resolve();
    await Promise.all([first, second]);

    expect(rows).toEqual([{ ...profile, value: { sdr: 25, hdr: 50, dolbyVision: 45 } }]);
  });

  it("drops queued edits when the active profile changes", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile, override], 32);
    const server = v2Mock.getMockImplementation()!;
    const firstWrite = deferred();
    const enteredWrite = deferred();
    v2Mock.mockImplementation(async (operation, options) => {
      if (operation === "PUT /api/v2/settings/values/{key}") {
        enteredWrite.resolve();
        await firstWrite.promise;
      }
      return server(operation, options);
    });
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });
    await waitFor(() => expect(result.current.brightness).toEqual(override.value));

    const saving = result.current.save({ sdr: 25 });
    await enteredWrite.promise;
    const results = Promise.allSettled([
      saving,
      result.current.reset(),
      result.current.save({ hdr: 50 }),
    ]);
    setProfileId("profile-2");
    firstWrite.resolve();

    expect((await results).map((result) => result.status)).toEqual([
      "fulfilled",
      "rejected",
      "rejected",
    ]);
    expect(rows).toEqual([profile, { ...override, value: { ...override.value, sdr: 25 } }]);
    expect(
      v2Mock.mock.calls.filter(([operation]) => /^(PUT|DELETE) /.test(operation)),
    ).toHaveLength(1);
  });
});
