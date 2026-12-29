import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import listEffectiveSettingsUnknownKey from "../../../../contracts/api/v2/fixtures/list_effective_settings_unknown_key.json";
import { V2ProblemError } from "@/api/v2/request";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { storage } from "@/utils/storage";
import { settingsCapabilitiesSupportKey, useSettingValue } from "./settingValues";

const v2Mock = vi.hoisted(() => vi.fn().mockResolvedValue(undefined));
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

// The effective read is profile-scoped: the server answers it only for the
// profile the request names, so the suites below act as a signed-in profile.
beforeEach(() => storage.set(storage.KEYS.PROFILE_ID, "profile-1"));
afterEach(() => storage.remove(storage.KEYS.PROFILE_ID));

function wrapper({ children }: { children: ReactNode }) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>;
}

describe("settings capability gates", () => {
  const revisionFive = {
    api_version: 1,
    manifest_revision: 5,
    contract_etag: "revision-five",
    supports_batched_effective: true,
    supports_idempotent_writes: true,
  };

  it("requires a compatible API and the definition's introduced revision", () => {
    expect(settingsCapabilitiesSupportKey(undefined, SETTING_KEYS.NAV_PRIMARY_MENU)).toBe(false);
    expect(
      settingsCapabilitiesSupportKey(
        { ...revisionFive, api_version: 2 },
        SETTING_KEYS.NAV_PRIMARY_MENU,
      ),
    ).toBe(false);
    expect(
      settingsCapabilitiesSupportKey(
        { ...revisionFive, manifest_revision: 4 },
        SETTING_KEYS.NAV_PRIMARY_MENU,
      ),
    ).toBe(false);
    expect(settingsCapabilitiesSupportKey(revisionFive, SETTING_KEYS.NAV_PRIMARY_MENU)).toBe(true);
  });
});

describe("keyed effective reads", () => {
  const effectiveCalls = () =>
    v2Mock.mock.calls.filter(
      ([operation]) => operation === "GET /api/v2/settings/values/effective",
    );

  afterEach(() => {
    cleanup();
    v2Mock.mockReset();
    v2Mock.mockResolvedValue(undefined);
  });

  it("shares one request between single-key reads started together", async () => {
    v2Mock.mockImplementation((operation: string) =>
      Promise.resolve(
        operation === "GET /api/v2/settings/values/effective" ? effectiveBody : undefined,
      ),
    );
    const effectiveBody = {
      items: [
        { key: SETTING_KEYS.UI_TITLE_ART, source: "profile", scope: "profile", value: false },
        { key: SETTING_KEYS.PLAYER_HDR_ENABLED, source: "default", value: true },
      ],
    };

    const { result } = renderHook(
      () => ({
        titleArt: useSettingValue<boolean>(SETTING_KEYS.UI_TITLE_ART),
        hdr: useSettingValue<boolean>(SETTING_KEYS.PLAYER_HDR_ENABLED),
      }),
      { wrapper },
    );

    await waitFor(() =>
      expect(result.current.titleArt.isSuccess && result.current.hdr.isSuccess).toBe(true),
    );
    expect(result.current.titleArt.value).toBe(false);
    expect(result.current.titleArt.source).toBe("profile");
    expect(result.current.hdr.source).toBe("default");
    expect(effectiveCalls()).toHaveLength(1);
    expect(v2Mock).toHaveBeenCalledWith("GET /api/v2/settings/values/effective", {
      query: expect.objectContaining({
        keys: expect.arrayContaining([SETTING_KEYS.UI_TITLE_ART, SETTING_KEYS.PLAYER_HDR_ENABLED]),
      }),
    });
  });

  it("keeps an unknown key's 422 with the read that asked for it", async () => {
    v2Mock.mockImplementation((operation: string, options?: { query?: { keys?: string[] } }) => {
      if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
      if (options?.query?.keys?.includes(SETTING_KEYS.PLAYER_HDR_ENABLED)) {
        return Promise.reject(
          new V2ProblemError(
            "GET /api/v2/settings/values/effective",
            listEffectiveSettingsUnknownKey,
            null,
          ),
        );
      }
      return Promise.resolve({
        items: [
          { key: SETTING_KEYS.UI_TITLE_ART, source: "profile", scope: "profile", value: false },
        ],
      });
    });

    const { result } = renderHook(
      () => ({
        titleArt: useSettingValue<boolean>(SETTING_KEYS.UI_TITLE_ART),
        hdr: useSettingValue<boolean>(SETTING_KEYS.PLAYER_HDR_ENABLED),
      }),
      { wrapper },
    );

    await waitFor(() =>
      expect(result.current.titleArt.isSuccess && result.current.hdr.isError).toBe(true),
    );
    expect(result.current.titleArt.value).toBe(false);
    expect(effectiveCalls()).toHaveLength(3);
  });
});
