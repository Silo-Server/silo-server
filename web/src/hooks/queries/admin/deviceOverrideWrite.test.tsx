import { createElement, type ReactNode } from "react";
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import {
  useAdminDevices,
  useAdminUserSettingCounts,
  useAdminUserSettings,
  useDeleteAdminUserDeviceSetting,
  useDeleteAdminUserSetting,
  useDeleteAllAdminUserDeviceSettingsForDevice,
  useUpdateAdminUserDeviceSetting,
  useUpdateAdminUserSetting,
} from "./users";
import { useAdminUserDevices } from "./userActivity";
import { useClearDeviceSettings } from "../devices";
import { useClearSettingValue, useSetSettingValue } from "../settingValues";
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
// The server's answer to a delete with nothing stored at that scope.
const alreadyGone = () =>
  new Response(
    JSON.stringify({
      type: "https://siloserver.org/docs/api/v2/problems/not_found",
      title: "Not found",
      status: 404,
      detail: "No value is set at this scope",
    }),
    { status: 404, headers: { "Content-Type": "application/problem+json" } },
  );

beforeEach(() => {
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// The subtitle appearance editor builds each save on the stored row, and a
// reopened editor starts from it, so the row must show a save as soon as the
// save settles, whether or not the list's refetch has come back.
it.each([
  ["creating the override", []],
  ["changing the override", [row("small", 1, "2026-11-22T00:00:00Z")]],
])(
  "shows a device override save in the user's stored values once it settles (%s)",
  async (_case, stored) => {
    let gets = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input instanceof Request ? input.url : input);
        const method = init?.method ?? (input instanceof Request ? input.method : "GET");
        if (method === "PUT") return json(row("medium", 2, "2026-11-23T00:00:00Z"));
        if (url.includes("/settings/values")) {
          gets += 1;
          // The refetch after the save never answers.
          return gets === 1 ? valuesPage(stored) : new Promise<Response>(() => undefined);
        }
        return json({ items: [], page: { has_more: false } });
      }),
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const { result } = renderHook(
      () => ({ stored: useAdminUserSettings(1), save: useUpdateAdminUserDeviceSetting() }),
      { wrapper },
    );
    await waitFor(() => expect(result.current.stored.isLoading).toBe(false));

    await act(() =>
      result.current.save.mutateAsync({
        userId: 1,
        profileId: "profile-a",
        deviceId: "device-a",
        key: "playback.subtitle_appearance",
        value: JSON.stringify({ fontSize: "medium" }),
      }),
    );

    await waitFor(() =>
      expect(result.current.stored.data).toMatchObject([
        {
          key: "playback.subtitle_appearance",
          scope: "profile_device",
          profile_id: "profile-a",
          device_id: "device-a",
          value: JSON.stringify({ fontSize: "medium" }),
          updated_at: "2026-11-23T00:00:00Z",
        },
      ]),
    );
  },
);

// A reopened editor reads its row and override flag from the same list, so a
// reset must take the row out as soon as the delete settles; otherwise the
// editor offers the deleted values again until a refetch answers. A reset the
// server answers with 404 (another admin or tab reset it first) ends the same
// way instead of failing on every retry.
it.each([
  [
    "one override",
    () => {
      const reset = useDeleteAdminUserDeviceSetting();
      return () =>
        reset.mutateAsync({
          userId: 1,
          profileId: "profile-a",
          deviceId: "device-a",
          key: "playback.subtitle_appearance",
        });
    },
    deleted,
  ],
  [
    "one override another tab already reset",
    () => {
      const reset = useDeleteAdminUserDeviceSetting();
      return () =>
        reset.mutateAsync({
          userId: 1,
          profileId: "profile-a",
          deviceId: "device-a",
          key: "playback.subtitle_appearance",
        });
    },
    alreadyGone,
  ],
  [
    "every override for the profile",
    () => {
      const reset = useDeleteAllAdminUserDeviceSettingsForDevice();
      return () =>
        reset.mutateAsync({
          userId: 1,
          profileId: "profile-a",
          deviceId: "device-a",
          keys: ["playback.subtitle_appearance"],
        });
    },
    deleted,
  ],
  [
    "a removal on the user's Preferences tab",
    () => {
      const remove = useDeleteAdminUserSetting();
      return () =>
        remove.mutateAsync({
          userId: 1,
          key: "playback.subtitle_appearance",
          identity: { scope: "profile_device", profileId: "profile-a", deviceId: "device-a" },
        });
    },
    deleted,
  ],
  [
    "a removal on the user's Preferences tab another tab already made",
    () => {
      const remove = useDeleteAdminUserSetting();
      return () =>
        remove.mutateAsync({
          userId: 1,
          key: "playback.subtitle_appearance",
          identity: { scope: "profile_device", profileId: "profile-a", deviceId: "device-a" },
        });
    },
    alreadyGone,
  ],
])("drops a reset device override from the stored values (%s)", async (_case, useReset, reply) => {
  const otherDevice = { ...row("large", 1, "2026-11-21T00:00:00Z"), device_id: "device-b" };
  let gets = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "DELETE") return reply();
      if (url.includes("/settings/values")) {
        gets += 1;
        // The refetch after the reset never answers.
        return gets === 1
          ? valuesPage([row("medium", 2, "2026-11-23T00:00:00Z"), otherDevice])
          : new Promise<Response>(() => undefined);
      }
      return json({ items: [], page: { has_more: false } });
    }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const { result } = renderHook(() => ({ stored: useAdminUserSettings(1), reset: useReset() }), {
    wrapper,
  });
  await waitFor(() => expect(result.current.stored.data).toHaveLength(2));

  await act(async () => {
    await result.current.reset();
  });

  await waitFor(() =>
    expect(result.current.stored.data).toMatchObject([
      { device_id: "device-b", value: JSON.stringify({ fontSize: "large" }) },
    ]),
  );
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
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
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

// The offline check ran when the save was queued. A save still waiting when
// the connection drops must not go out after it returns.
it("refuses a queued device override save when the connection drops while it waits", async () => {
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
    save = result.current.save
      .mutateAsync({ ...target, key, value: JSON.stringify({ fontSize: "large" }) })
      .catch((err: unknown) => err);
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
});

it("drops the overrides a reset-all removed before a later delete failed", async () => {
  const subtitles = row("medium", 2, "2026-11-23T00:00:00Z");
  const speed = { ...row("medium", 1, "2026-11-23T00:00:00Z"), key: "player.playback_speed" };
  let gets = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "DELETE") {
        return url.includes("player.playback_speed")
          ? new Response(JSON.stringify({ status: 500, title: "Internal" }), {
              status: 500,
              headers: { "Content-Type": "application/problem+json" },
            })
          : new Response(null, { status: 204 });
      }
      if (url.includes("/settings/values")) {
        gets += 1;
        return gets === 1 ? valuesPage([subtitles, speed]) : new Promise<Response>(() => undefined);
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
      reset: useDeleteAllAdminUserDeviceSettingsForDevice(),
    }),
    { wrapper },
  );
  await waitFor(() => expect(result.current.stored.data).toHaveLength(2));

  await act(async () => {
    await result.current.reset
      .mutateAsync({
        userId: 1,
        profileId: "profile-a",
        deviceId: "device-a",
        keys: ["playback.subtitle_appearance", "player.playback_speed"],
      })
      .catch(() => undefined);
  });

  await waitFor(() =>
    expect(result.current.stored.data).toMatchObject([{ key: "player.playback_speed" }]),
  );
  expect(result.current.stored.data).toHaveLength(1);
});

// The server clears both halves of a mirrored pair in one delete, so the
// cached list must lose both, or the device still counts and offers a reset
// for an override that is gone.
it("drops the mirrored intro skip row a reset clears with it", async () => {
  const introRow = (key: string, value: unknown, device_id = "device-a") => ({
    ...row("medium", 1, "2026-11-23T00:00:00Z"),
    key,
    value,
    device_id,
  });
  let gets = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "DELETE") return new Response(null, { status: 204 });
      if (url.includes("/settings/values")) {
        gets += 1;
        return gets === 1
          ? valuesPage([
              introRow("playback.intro_skip_mode", "always"),
              introRow("playback.auto_skip_intro", true),
              introRow("playback.auto_skip_intro", true, "device-b"),
            ])
          : new Promise<Response>(() => undefined);
      }
      return json({ items: [], page: { has_more: false } });
    }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const { result } = renderHook(
    () => ({ stored: useAdminUserSettings(1), reset: useDeleteAdminUserDeviceSetting() }),
    { wrapper },
  );
  await waitFor(() => expect(result.current.stored.data).toHaveLength(3));

  await act(async () => {
    await result.current.reset.mutateAsync({
      userId: 1,
      profileId: "profile-a",
      deviceId: "device-a",
      key: "playback.intro_skip_mode",
    });
  });

  await waitFor(() =>
    expect(result.current.stored.data).toMatchObject([
      { key: "playback.auto_skip_intro", device_id: "device-b" },
    ]),
  );
});

// Each delete of a mirrored key clears both halves, so a second delete for the
// pair would erase an intro skip save that landed after the first one.
it("sends one delete for the mirrored intro skip pair in a reset-all", async () => {
  const introRow = (key: string, value: unknown) => ({
    ...row("medium", 1, "2026-11-23T00:00:00Z"),
    key,
    value,
  });
  const deleted: string[] = [];
  let gets = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "DELETE") {
        deleted.push(
          decodeURIComponent(new URL(url, "http://silo.test").pathname.split("/").pop()!),
        );
        return new Response(null, { status: 204 });
      }
      if (url.includes("/settings/values")) {
        gets += 1;
        return gets === 1
          ? valuesPage([
              introRow("playback.intro_skip_mode", "always"),
              introRow("playback.auto_skip_intro", true),
              row("medium", 2, "2026-11-23T00:00:00Z"),
            ])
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
      reset: useDeleteAllAdminUserDeviceSettingsForDevice(),
    }),
    { wrapper },
  );
  await waitFor(() => expect(result.current.stored.data).toHaveLength(3));

  await act(async () => {
    await result.current.reset.mutateAsync({
      userId: 1,
      profileId: "profile-a",
      deviceId: "device-a",
      keys: [
        "playback.intro_skip_mode",
        "playback.auto_skip_intro",
        "playback.subtitle_appearance",
      ],
    });
  });

  expect(deleted).toEqual(["playback.intro_skip_mode", "playback.subtitle_appearance"]);
  await waitFor(() => expect(result.current.stored.data).toEqual([]));
});

// The server writes both halves of a mirrored pair in one save, but answers
// with the addressed row only, so the cached list must add the other half too.
it.each([
  ["Skip intros, from no override", "playback.intro_skip_mode", "always", [], "true"],
  ["Skip intros set to never", "playback.intro_skip_mode", "never", [], "false"],
  [
    "the old switch, over an existing pair",
    "playback.auto_skip_intro",
    "false",
    [
      ["playback.intro_skip_mode", "always"],
      ["playback.auto_skip_intro", true],
    ],
    "ask",
  ],
] as const)(
  "shows the mirrored intro skip row a save writes with it (%s)",
  async (_case, key, value, stored, mirroredValue) => {
    const introRow = (rowKey: string, rowValue: unknown, updated_at = "2026-11-22T00:00:00Z") => ({
      ...row("medium", 1, updated_at),
      key: rowKey,
      value: rowValue,
    });
    let gets = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input instanceof Request ? input.url : input);
        const method = init?.method ?? (input instanceof Request ? input.method : "GET");
        if (method === "PUT") {
          return json(
            introRow(
              key,
              // The boolean key stores a boolean, not the string the form sends.
              value === "false" ? false : value,
              "2026-11-23T00:00:00Z",
            ),
          );
        }
        if (url.includes("/settings/values")) {
          gets += 1;
          // The refetch after the save never answers.
          return gets === 1
            ? valuesPage(stored.map(([k, v]) => introRow(k, v)))
            : new Promise<Response>(() => undefined);
        }
        return json({ items: [], page: { has_more: false } });
      }),
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const { result } = renderHook(
      () => ({ stored: useAdminUserSettings(1), save: useUpdateAdminUserDeviceSetting() }),
      { wrapper },
    );
    await waitFor(() => expect(result.current.stored.data).toHaveLength(stored.length));

    await act(() =>
      result.current.save.mutateAsync({
        userId: 1,
        profileId: "profile-a",
        deviceId: "device-a",
        key,
        value,
      }),
    );

    const mirror =
      key === "playback.intro_skip_mode" ? "playback.auto_skip_intro" : "playback.intro_skip_mode";
    await waitFor(() => expect(result.current.stored.data).toHaveLength(2));
    expect(result.current.stored.data).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ key, value, updated_at: "2026-11-23T00:00:00Z" }),
        expect.objectContaining({
          key: mirror,
          scope: "profile_device",
          profile_id: "profile-a",
          device_id: "device-a",
          value: mirroredValue,
          updated_at: "2026-11-23T00:00:00Z",
        }),
      ]),
    );
  },
);

// Admin › Devices and the account's device card count each device's
// overrides from their own cached lists, so a write to a device-level value,
// from any admin screen, must refetch both or they keep the old counts.
it.each([
  [
    "a save on the user's Preferences tab",
    () => {
      const save = useUpdateAdminUserSetting();
      return () =>
        save.mutateAsync({
          userId: 1,
          key: "playback.subtitle_appearance",
          identity: { scope: "profile_device", profileId: "profile-a", deviceId: "device-a" },
          value: JSON.stringify({ fontSize: "medium" }),
        });
    },
  ],
  [
    "a removal on the user's Preferences tab",
    () => {
      const remove = useDeleteAdminUserSetting();
      return () =>
        remove.mutateAsync({
          userId: 1,
          key: "playback.subtitle_appearance",
          identity: { scope: "profile_device", profileId: "profile-a", deviceId: "device-a" },
        });
    },
  ],
  [
    "a reset in Admin › Devices",
    () => {
      const reset = useDeleteAdminUserDeviceSetting();
      return () =>
        reset.mutateAsync({
          userId: 1,
          profileId: "profile-a",
          deviceId: "device-a",
          key: "playback.subtitle_appearance",
        });
    },
  ],
])("refetches the device override counts after %s", async (_case, useWrite) => {
  // The server's count for device-a; any write changes it.
  let overrides = 2;
  const device = () => ({
    device_id: "device-a",
    user_id: "1",
    device_name: "TV",
    device_platform: "",
    last_seen_at: null,
    last_updated: null,
    override_count: overrides,
    profiles: [],
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "PUT" || method === "DELETE") overrides = 1;
      if (method === "PUT") return json(row("medium", 2, "2026-11-23T00:00:00Z"));
      if (method === "DELETE") return deleted();
      const path = new URL(url, "http://silo.test").pathname;
      if (path.endsWith("/admin/devices") || path.endsWith("/admin/users/1/devices")) {
        return json({ items: [device()], page: { has_more: false } });
      }
      if (path.includes("/settings/values")) {
        return valuesPage([row("small", 1, "2026-11-22T00:00:00Z")]);
      }
      return json({ items: [], page: { has_more: false } });
    }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const { result } = renderHook(
    () => ({
      fleet: useAdminDevices(),
      account: useAdminUserDevices(1),
      stored: useAdminUserSettings(1),
      write: useWrite(),
    }),
    { wrapper },
  );
  await waitFor(() => {
    expect(result.current.fleet.data?.[0]?.override_count).toBe(2);
    expect(result.current.account.data?.[0]?.override_count).toBe(2);
    expect(result.current.stored.isLoading).toBe(false);
  });

  await act(async () => {
    await result.current.write();
  });

  await waitFor(() => {
    expect(result.current.fleet.data?.[0]?.override_count).toBe(1);
    expect(result.current.account.data?.[0]?.override_count).toBe(1);
  });
});

// An admin who changes a device-level value for their own browser in Settings
// changes that device's override count, which Admin › Devices, the account's
// Devices card and its Preferences tab all show. They must show the new count
// once the write settles instead of the old one until their lists go stale.
it.each([
  [
    "saving your own device value",
    0,
    () => {
      const set = useSetSettingValue();
      return () =>
        set.mutateAsync({
          key: "playback.subtitle_appearance",
          value: { fontSize: "medium" },
          identity: { scope: "profile_device" },
        });
    },
  ],
  [
    "clearing your own device value",
    1,
    () => {
      const clear = useClearSettingValue();
      return () =>
        clear.mutateAsync({
          key: "playback.subtitle_appearance",
          identity: { scope: "profile_device" },
        });
    },
  ],
  [
    "resetting your own device in Settings › Devices",
    1,
    () => {
      const reset = useClearDeviceSettings();
      return () => reset.mutateAsync({ deviceId: "device-a" });
    },
  ],
])("shows the new admin device counts after %s", async (_case, before, useWrite) => {
  let overrides = before;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input instanceof Request ? input.url : input), "http://test");
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "PUT") {
        overrides = 1;
        return json(row("medium", 2, "2026-11-23T00:00:00Z"));
      }
      if (method === "DELETE") {
        overrides = 0;
        return deleted();
      }
      const device = { device_id: "device-a", override_count: overrides, profiles: [] };
      if (url.pathname === "/api/v2/admin/devices")
        return json({ items: [{ ...device, user_id: 1 }], page: { has_more: false } });
      if (url.pathname === "/api/v2/admin/users/1/devices")
        return json({ items: [device], page: { has_more: false } });
      if (url.pathname === "/api/v2/admin/users/1/settings/values")
        return valuesPage(overrides ? [row("medium", 1, "2026-11-22T00:00:00Z")] : []);
      return json({ items: [], page: { has_more: false } });
    }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const useCounts = () => {
    const devices = useAdminDevices();
    const account = useAdminUserDevices(1);
    const stored = useAdminUserSettingCounts(1);
    return {
      devices: devices.data?.[0]?.override_count,
      account: account.data?.[0]?.override_count,
      stored: stored.isLoading ? undefined : stored.device,
    };
  };
  // The admin pages are open first, then left for Settings, where the write
  // happens, then opened again.
  const admin = renderHook(useCounts, { wrapper });
  await waitFor(() =>
    expect(admin.result.current).toEqual({ devices: before, account: before, stored: before }),
  );
  admin.unmount();
  const settings = renderHook(() => useWrite(), { wrapper });
  await act(async () => {
    await settings.result.current();
  });
  settings.unmount();

  const after = 1 - before;
  const reopened = renderHook(useCounts, { wrapper });
  await waitFor(() =>
    expect(reopened.result.current).toEqual({ devices: after, account: after, stored: after }),
  );
});
