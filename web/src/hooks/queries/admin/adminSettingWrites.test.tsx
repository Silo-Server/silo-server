import { createElement, type ReactNode } from "react";
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import {
  useAdminUserSettings,
  useDeleteAdminUserDeviceSetting,
  useDeleteAllAdminUserDeviceSettingsForDevice,
  useUpdateAdminUserDeviceSetting,
} from "./users";
import { SettingWriteOfflineError } from "../settingWriteOffline";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const json = (body: unknown) =>
  new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
const row = (fontSize: string, revision: number, updated_at: string) => ({
  key: "playback.subtitle_appearance",
  scope: "profile_device",
  profile_id: "profile-a",
  device_id: "device-a",
  value: { fontSize },
  revision,
  updated_at,
});
const valuesPage = (items: unknown[]) => json({ revision: 1, page: { has_more: false }, items });
const deleted = () => new Response(null, { status: 204 });

beforeEach(() => {
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// A save made while its override's reset is still answering waits for the
// reset, so the late answer can't drop the row the save stored.
it.each([
  ["one override", false],
  ["every override for the profile", true],
])(
  "sends a device override save made during its reset once the reset answers (%s)",
  async (_case, all) => {
    let releaseDelete: (r: Response) => void = () => undefined;
    const writes: string[] = [];
    let gets = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input instanceof Request ? input.url : input);
        const method = init?.method ?? (input instanceof Request ? input.method : "GET");
        if (method !== "GET") writes.push(method);
        if (method === "DELETE") {
          return new Promise<Response>((resolve) => {
            releaseDelete = resolve;
          });
        }
        if (method === "PUT") return json(row("large", 1, "2026-11-24T00:00:00Z"));
        if (url.includes("/settings/values")) {
          gets += 1;
          // Refetches never answer, so the list shows only what the writes put there.
          return gets === 1
            ? valuesPage([row("medium", 2, "2026-11-23T00:00:00Z")])
            : new Promise<Response>(() => undefined);
        }
        return json({ items: [], page: { has_more: false } });
      }),
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const { result } = renderHook(
      () => ({
        stored: useAdminUserSettings(1),
        resetOne: useDeleteAdminUserDeviceSetting(),
        resetAll: useDeleteAllAdminUserDeviceSettingsForDevice(),
        save: useUpdateAdminUserDeviceSetting(),
      }),
      { wrapper },
    );
    await waitFor(() => expect(result.current.stored.data).toHaveLength(1));
    const target = { userId: 1, profileId: "profile-a", deviceId: "device-a" };
    const key = "playback.subtitle_appearance";

    let reset: Promise<unknown> = Promise.resolve();
    let save: Promise<unknown> = Promise.resolve();
    act(() => {
      reset = all
        ? result.current.resetAll.mutateAsync({ ...target, keys: [key] })
        : result.current.resetOne.mutateAsync({ ...target, key });
    });
    await waitFor(() => expect(writes).toEqual(["DELETE"]));
    act(() => {
      save = result.current.save.mutateAsync({
        ...target,
        key,
        value: JSON.stringify({ fontSize: "large" }),
      });
    });
    // Queued behind the reset: paused, so no PUT can go out until the reset settles.
    await waitFor(() => expect(result.current.save.isPaused).toBe(true));
    expect(writes).toEqual(["DELETE"]);

    await act(async () => {
      releaseDelete(deleted());
      await Promise.all([reset, save]);
    });

    expect(writes).toEqual(["DELETE", "PUT"]);
    // The cached list itself: the editor reads it, and the hook may not have
    // rendered the last change yet.
    const [settings] = client
      .getQueryCache()
      .findAll({ predicate: ({ queryKey }) => queryKey.includes("settings") });
    expect(settings?.state.data).toMatchObject([
      { key, value: { fontSize: "large" }, revision: 1, updated_at: "2026-11-24T00:00:00Z" },
    ]);
  },
);

// The offline check ran when the write was queued. A write still waiting when
// the connection drops must not go out after it returns, and a reset-all
// refused before its first delete reports as an offline refusal.
it.each([
  ["save", false],
  ["reset-all", true],
])(
  "refuses a queued device override %s when the connection drops while it waits",
  async (_case, all) => {
    let releaseDelete: (r: Response) => void = () => undefined;
    const writes: string[] = [];
    let gets = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input instanceof Request ? input.url : input);
        const method = init?.method ?? (input instanceof Request ? input.method : "GET");
        if (method !== "GET") writes.push(method);
        if (method === "DELETE") {
          return new Promise<Response>((resolve) => {
            releaseDelete = resolve;
          });
        }
        if (method === "PUT") return json(row("large", 1, "2026-11-24T00:00:00Z"));
        if (url.includes("/settings/values")) {
          gets += 1;
          return gets === 1
            ? valuesPage([row("medium", 2, "2026-11-23T00:00:00Z")])
            : new Promise<Response>(() => undefined);
        }
        return json({ items: [], page: { has_more: false } });
      }),
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const { result } = renderHook(
      () => ({
        stored: useAdminUserSettings(1),
        reset: useDeleteAdminUserDeviceSetting(),
        resetAll: useDeleteAllAdminUserDeviceSettingsForDevice(),
        save: useUpdateAdminUserDeviceSetting(),
      }),
      { wrapper },
    );
    await waitFor(() => expect(result.current.stored.data).toHaveLength(1));
    const target = { userId: 1, profileId: "profile-a", deviceId: "device-a" };
    const key = "playback.subtitle_appearance";

    let reset: Promise<unknown> = Promise.resolve();
    let save: Promise<unknown> = Promise.resolve();
    act(() => {
      reset = result.current.reset.mutateAsync({ ...target, key });
    });
    await waitFor(() => expect(writes).toEqual(["DELETE"]));
    act(() => {
      save = (
        all
          ? result.current.resetAll.mutateAsync({ ...target, keys: [key] })
          : result.current.save.mutateAsync({
              ...target,
              key,
              value: JSON.stringify({ fontSize: "large" }),
            })
      ).catch((err: unknown) => err);
    });
    onlineManager.setOnline(false);
    try {
      await act(async () => {
        releaseDelete(deleted());
        await reset;
      });
      expect(await save).toBeInstanceOf(SettingWriteOfflineError);
    } finally {
      onlineManager.setOnline(true);
    }
    expect(writes).toEqual(["DELETE"]);
  },
);
