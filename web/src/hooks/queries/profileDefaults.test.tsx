import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  setAccessToken,
  setProfileId,
  setProfileToken,
  StaleApiRequestContextError,
} from "@/api/client";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { storage } from "@/utils/storage";
import { useAutoPlayNextSetting } from "./autoPlayNext";
import { useProfileDefaultWriter } from "./profileDefaults";
import type { EffectiveSettingsMap } from "./settingValues";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));

function wrapper() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
}

const NEXT_UP_SECONDS = SETTING_KEYS.PLAYBACK_NEXT_UP_PROMPT_SECONDS;
const MAX_BITRATE = SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS;

const deviceOverrideMap: EffectiveSettingsMap = {
  [NEXT_UP_SECONDS]: {
    key: NEXT_UP_SECONDS,
    value: 30,
    source: "profile_device",
    constrained: false,
  },
};

describe("useProfileDefaultWriter", () => {
  beforeEach(() => {
    v2Mock.mockReset();
    setAccessToken("test");
    setProfileId("first");
    setProfileToken(null);
  });

  afterEach(() => {
    setProfileToken(null);
    setProfileId(null);
    setAccessToken(null);
  });

  it("stops before clearing a device override when the active profile changes during save", async () => {
    const requests: string[] = [];
    v2Mock.mockImplementation(async (operation: string) => {
      const method = operation.split(" ")[0];
      requests.push(`${method} ${storage.get(storage.KEYS.PROFILE_ID)}`);
      if (method === "PUT") setProfileId("second");
    });

    const { result } = renderHook(() => useProfileDefaultWriter(deviceOverrideMap), {
      wrapper: wrapper(),
    });

    await act(async () => {
      await expect(result.current.save(NEXT_UP_SECONDS, 10)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });

    expect(requests).toEqual(["PUT first"]);
  });

  it("stops before clearing the device row when the active profile changes during reset", async () => {
    const requests: string[] = [];
    v2Mock.mockImplementation(
      async (operation: string, options?: { query?: { scope?: string } }) => {
        const method = operation.split(" ")[0];
        const scope = options?.query?.scope;
        requests.push(`${method} ${scope} ${storage.get(storage.KEYS.PROFILE_ID)}`);
        if (scope === "profile") setProfileId("second");
      },
    );

    const { result } = renderHook(() => useProfileDefaultWriter(undefined), {
      wrapper: wrapper(),
    });

    await act(async () => {
      await expect(result.current.reset(MAX_BITRATE)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });

    expect(requests).toEqual(["DELETE profile first"]);
  });

  it("refuses writes before the first request when no profile authority is active", async () => {
    setAccessToken(null);
    setProfileId(null);

    const { result } = renderHook(() => useProfileDefaultWriter(deviceOverrideMap), {
      wrapper: wrapper(),
    });

    await act(async () => {
      await expect(result.current.save(NEXT_UP_SECONDS, 10)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
      await expect(result.current.reset(MAX_BITRATE)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });

    expect(v2Mock).not.toHaveBeenCalled();
  });

  it("composes a caller-supplied assertActive with the default profile guard", async () => {
    const requests: string[] = [];
    v2Mock.mockImplementation(async (operation: string) => {
      const method = operation.split(" ")[0];
      requests.push(`${method} ${storage.get(storage.KEYS.PROFILE_ID)}`);
      if (method === "PUT") setProfileId("second");
    });

    const { result } = renderHook(() => useProfileDefaultWriter(deviceOverrideMap), {
      wrapper: wrapper(),
    });

    // Caller's earlier check still aborts before the first write.
    await act(async () => {
      await expect(
        result.current.save(NEXT_UP_SECONDS, 10, () => {
          throw new StaleApiRequestContextError();
        }),
      ).rejects.toBeInstanceOf(StaleApiRequestContextError);
    });
    expect(requests).toEqual([]);

    // Even when a caller passes a custom check that does not inspect profile
    // authority, the default guard still blocks the follow-up device clear.
    const callerCheck = vi.fn();
    await act(async () => {
      await expect(result.current.save(NEXT_UP_SECONDS, 10, callerCheck)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });
    expect(callerCheck).toHaveBeenCalledTimes(2);
    expect(requests).toEqual(["PUT first"]);
  });

  it("stops before clearing a device override when PIN token generation advances mid-save", async () => {
    setProfileToken("pin-proof");
    const requests: string[] = [];
    v2Mock.mockImplementation(async (operation: string) => {
      const method = operation.split(" ")[0];
      requests.push(`${method} ${storage.get(storage.KEYS.PROFILE_ID)}`);
      if (method === "PUT") {
        // Removing and reinstalling the same proof advances profileTokenGeneration.
        setProfileToken(null);
        setProfileToken("pin-proof");
      }
    });

    const { result } = renderHook(() => useProfileDefaultWriter(deviceOverrideMap), {
      wrapper: wrapper(),
    });

    await act(async () => {
      await expect(result.current.save(NEXT_UP_SECONDS, 10)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });

    expect(requests).toEqual(["PUT first"]);
  });

  it("turns a late write failure after a profile switch into StaleApiRequestContextError", async () => {
    v2Mock.mockImplementation(async () => {
      setProfileId("second");
      throw new Error("network failed");
    });

    const { result } = renderHook(() => useProfileDefaultWriter(deviceOverrideMap), {
      wrapper: wrapper(),
    });

    await act(async () => {
      await expect(result.current.save(NEXT_UP_SECONDS, 10)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });
  });

  it("stops useAutoPlayNextSetting before clearing a device override after a profile switch", async () => {
    const key = SETTING_KEYS.PLAYBACK_AUTO_PLAY_NEXT;
    const writes: string[] = [];
    v2Mock.mockImplementation(async (operation: string) => {
      if (operation === "GET /api/v2/settings/values/effective") {
        return {
          revision: 1,
          items: [{ key, value: false, source: "profile_device", definition_revision: 1 }],
        };
      }
      const method = operation.split(" ")[0];
      writes.push(`${method} ${storage.get(storage.KEYS.PROFILE_ID)}`);
      if (method === "PUT") setProfileId("second");
    });

    const { result } = renderHook(() => useAutoPlayNextSetting(), { wrapper: wrapper() });
    await waitFor(() => expect(result.current.hasDeviceOverride).toBe(true));

    await act(async () => {
      await expect(result.current.setEnabled(true)).rejects.toBeInstanceOf(
        StaleApiRequestContextError,
      );
    });

    expect(writes).toEqual(["PUT first"]);
  });

  it("stops before dispatch when the active profile changes during onMutate without caching secrets", async () => {
    setProfileToken("secret-pin-proof");
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    const customWrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);

    const { result } = renderHook(() => useProfileDefaultWriter(deviceOverrideMap), {
      wrapper: customWrapper,
    });

    await act(async () => {
      // Switching synchronously after invoking save lands in TanStack Query's
      // await onMutate microtask gap before mutationFn dispatches v2().
      const pending = result.current.save(NEXT_UP_SECONDS, 10);
      setProfileId("second");
      await expect(pending).rejects.toBeInstanceOf(StaleApiRequestContextError);
    });

    expect(v2Mock).not.toHaveBeenCalled();
    const cachedVariables = JSON.stringify(
      client
        .getMutationCache()
        .getAll()
        .map((mutation) => mutation.state.variables),
    );
    expect(cachedVariables).not.toContain("secret-pin-proof");
    expect(cachedVariables).not.toContain('"accessToken"');
  });
});
