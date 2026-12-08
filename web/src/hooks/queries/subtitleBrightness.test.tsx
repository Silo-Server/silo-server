import { renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { DEFAULT_SUBTITLE_BRIGHTNESS } from "@/lib/subtitleBrightness";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { v2Problem } from "@/api/v2/problems.test-support";
import type { V2Result } from "@/api/v2/request";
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

  it("displays the override and preserves the profile's untouched HDR and DV values on save", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile, override], 32);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });

    await waitFor(() => expect(result.current.brightness).toEqual(override.value));

    await result.current.save({ sdr: 25 });

    expect(v2Mock).toHaveBeenCalledWith(
      "GET /api/v2/settings/values",
      expect.objectContaining({
        query: expect.objectContaining({ scope: "profile", keys: [KEY] }),
      }),
    );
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

  it("resolves the inherited value after reset before merging the following edit", async () => {
    const rows = fakeSettingsServer(v2Mock, KEY, [profile, override], 32);
    const server = v2Mock.getMockImplementation()!;
    const resetGate = deferred();
    const enteredReset = deferred();
    const inherited = { sdr: 80, hdr: 90, dolbyVision: 75 };
    v2Mock.mockImplementation(async (operation, options) => {
      if (
        operation === "DELETE /api/v2/settings/values/{key}" &&
        options.query.scope === "profile"
      ) {
        enteredReset.resolve();
        await resetGate.promise;
      }
      if (operation === "GET /api/v2/settings/values/effective") {
        const result: V2Result<"GET /api/v2/settings/values/effective"> = await server(
          operation,
          options,
        );
        return {
          ...result,
          items: result.items.map((item) =>
            item.source === "default" ? { ...item, value: inherited } : item,
          ),
        };
      }
      return server(operation, options);
    });
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleBrightnessSetting(), { wrapper });
    await waitFor(() => expect(result.current.brightness).toEqual(override.value));

    const reset = result.current.reset();
    await enteredReset.promise;
    const edit = result.current.save({ hdr: 50 });
    resetGate.resolve();

    await expect(reset).resolves.toEqual(inherited);
    await edit;
    expect(rows).toEqual([{ ...profile, value: { ...inherited, hdr: 50 } }]);
  });

  it("drops queued edits and the pending device clear when the active profile changes", async () => {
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
      "rejected",
      "rejected",
      "rejected",
    ]);
    expect(rows).toEqual([{ ...profile, value: { ...profile.value, sdr: 25 } }, override]);
    expect(
      v2Mock.mock.calls.filter(([operation]) => /^(PUT|DELETE) /.test(operation)),
    ).toHaveLength(1);
  });
});
