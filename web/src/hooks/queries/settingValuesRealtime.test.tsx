import { describe, expect, it, vi, beforeEach } from "vitest";
import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, waitFor } from "@testing-library/react";

import { SETTING_KEYS } from "@/lib/settingsContract";
import { mediaSurfaceKeys, sectionKeys } from "./keys";
import { storage } from "@/utils/storage";
import { useSettingValuesRealtime } from "./settingValues";
import type { EventChannelHandlers } from "@/components/realtimeEventsContext";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

// The provider owns the websocket; the hook under test only cares that it
// subscribes the right channel and what it does with a frame. Capturing the
// handlers lets the test push a frame the way the socket would.
const subscriptions = vi.hoisted(
  () => [] as { channel: string; handlers?: EventChannelHandlers }[],
);
vi.mock("@/components/realtimeEventsContext", async () => {
  const { useEffect } = await vi.importActual<typeof import("react")>("react");
  return {
    useEventChannel: (channel: string, handlers?: EventChannelHandlers) => {
      useEffect(() => {
        const entry = { channel, handlers };
        subscriptions.push(entry);
        return () => {
          const index = subscriptions.indexOf(entry);
          if (index >= 0) subscriptions.splice(index, 1);
        };
      }, [channel, handlers]);
    },
  };
});

function Subscriber() {
  useSettingValuesRealtime();
  return null;
}

function createHarness() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return { queryClient, wrapper };
}

function changedFrame(data: { key: string; scope: string; profile_id?: string }) {
  return {
    type: "event",
    channel: "user_settings",
    event: "user_settings.changed",
    event_id: "e1",
    timestamp: new Date().toISOString(),
    data,
  };
}

describe("useSettingValuesRealtime", () => {
  beforeEach(() => {
    v2Mock.mockReset();
    subscriptions.length = 0;
    storage.set(storage.KEYS.PROFILE_ID, "profile-1");
  });

  it.each(["profile-1", "profile-2"])(
    "refreshes Home only for its active profile (%s)",
    async (profileId) => {
      const { queryClient, wrapper } = createHarness();
      const homeKey = sectionKeys.homeItems("recent");
      queryClient.setQueryData(homeKey, { section: { items: [{ content_id: "watched" }] } });
      queryClient.setQueryData(mediaSurfaceKeys.refreshSignal(), 0);
      render(<Subscriber />, { wrapper });
      subscriptions
        .find((entry) => entry.channel === "user_settings")
        ?.handlers?.onEvent?.(
          changedFrame({
            key: SETTING_KEYS.HOME_HIDE_WATCHED_ITEMS,
            scope: "profile",
            profile_id: profileId,
          }),
        );
      await waitFor(() => {
        expect(queryClient.getQueryState(homeKey)?.isInvalidated).toBe(profileId === "profile-1");
        expect(queryClient.getQueryData(mediaSurfaceKeys.refreshSignal())).toBe(
          profileId === "profile-1" ? 1 : 0,
        );
      });
    },
  );
});
