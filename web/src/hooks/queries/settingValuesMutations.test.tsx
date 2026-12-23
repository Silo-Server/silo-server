import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { deviceKeys, settingsKeys } from "./keys";
import { useClearSettingValue, useSetSettingValue } from "./settingValues";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

function createHarness() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return { queryClient, wrapper };
}

describe("typed setting mutations", () => {
  beforeEach(() => {
    v2Mock.mockReset();
  });

  it.each([
    {
      outcome: "an ambiguous write failure",
      rejection: new TypeError("network connection lost"),
      message: "network connection lost",
      clear: false,
    },
    {
      outcome: "an already-cleared response",
      rejection: v2Problem(404, "not_found", "setting not found"),
      message: "setting not found",
      clear: true,
    },
  ])(
    "reconciles effective settings and device summaries after $outcome",
    async ({ rejection, message, clear }) => {
      v2Mock.mockRejectedValueOnce(rejection);
      const { queryClient, wrapper } = createHarness();
      const invalidateQueries = vi.spyOn(queryClient, "invalidateQueries");
      const { result } = renderHook(
        () => ({ set: useSetSettingValue(), clear: useClearSettingValue() }),
        { wrapper },
      );
      const key = SETTING_KEYS.UI_LIBRARY_PAGE_STATE;
      const identity = { scope: "profile_device" } as const;

      await act(async () => {
        await expect(
          clear
            ? result.current.clear.mutateAsync({ key, identity })
            : result.current.set.mutateAsync({
                key,
                value: { version: 1, libraries: {} },
                identity,
              }),
        ).rejects.toThrow(message);
      });

      expect(invalidateQueries).toHaveBeenCalledWith({
        queryKey: [...settingsKeys.all, "values"],
      });
      expect(invalidateQueries).toHaveBeenCalledWith({ queryKey: deviceKeys.all });
    },
  );

  // A write held until reconnect, or sent once the connection returns, would
  // replace whatever another device saved to the same key in the meantime.
  it.each([false, true])("refuses an offline write at once, unsent (clear: %s)", async (clear) => {
    onlineManager.setOnline(false);
    try {
      const { wrapper } = createHarness();
      const { result } = renderHook(
        () => ({ set: useSetSettingValue(), clear: useClearSettingValue() }),
        { wrapper },
      );
      const key = SETTING_KEYS.NAV_PRIMARY_MENU;
      const identity = { scope: "profile_client" } as const;

      let outcome: unknown = "pending";
      act(() => {
        const write = clear
          ? result.current.clear.mutateAsync({ key, identity })
          : result.current.set.mutateAsync({ key, value: { items: [] }, identity });
        write.then(
          () => (outcome = "saved"),
          (error: unknown) => (outcome = error),
        );
      });

      await waitFor(() => expect(outcome).toMatchObject({ name: "SettingWriteOfflineError" }));
      expect(v2Mock).not.toHaveBeenCalled();
    } finally {
      onlineManager.setOnline(true);
    }
  });
});
