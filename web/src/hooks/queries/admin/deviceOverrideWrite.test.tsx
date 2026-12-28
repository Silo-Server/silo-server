import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import { AdminSubtitleAppearanceDialog } from "@/components/admin/AdminSubtitleAppearanceDialog";
import {
  useAdminUserSettings,
  useChangeAdminDeviceSubtitles,
  useDeleteAllAdminUserDeviceSettingsForDevice,
  useUpdateAdminUserDeviceSetting,
} from "./users";
import { settingsCapabilitiesQuery, useSettingsCapabilities } from "../settingValues";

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
it.each([["changing the override", [row("small", 1, "2026-11-22T00:00:00Z")]]])(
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

/** The stored rows and the subtitle save, over a server whose list answers once and then as told. */
async function openSubtitles(
  answer: (method: string, url: string) => Response | undefined,
  relist: () => Promise<Response>,
) {
  const place = { ...row("", 1, "2026-11-22T00:00:00Z"), key: "player.subtitle_place" };
  const stored = [row("small", 1, "2026-11-22T00:00:00Z"), { ...place, value: { positionY: 30 } }];
  const sent: string[] = [];
  let lists = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? "GET";
      if (method !== "GET") sent.push(`${method} ${new URL(url, "http://silo.test").pathname}`);
      const answered = answer(method, url);
      if (answered) return answered;
      if (url.includes("/contract/capabilities")) {
        return json({ api_version: 1, manifest_revision: 40, supports_batched_writes: true });
      }
      if (!url.includes("/settings/values")) return json({ items: [], page: { has_more: false } });
      return ++lists === 1 ? valuesPage(stored) : relist();
    }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const { result } = renderHook(
    () => {
      useSettingsCapabilities();
      return { stored: useAdminUserSettings(1), save: useChangeAdminDeviceSubtitles() };
    },
    { wrapper },
  );
  await waitFor(() => expect(result.current.stored.data).toHaveLength(2));
  await waitFor(() =>
    expect(client.getQueryData(settingsCapabilitiesQuery.queryKey)).toBeDefined(),
  );
  const pickTop = () =>
    result.current.save.mutateAsync({
      userId: 1,
      profileId: "profile-a",
      deviceId: "device-a",
      change: { fontSize: "small", position: "top", place: {} },
    });
  const shown = () => result.current.stored.data.map(({ key, value }) => [key, value]);
  return { pickTop, shown, sent, stored };
}
const topStyle = { fontSize: "small", position: "top" } as const;
const TOP_ROW = ["playback.subtitle_appearance", JSON.stringify(topStyle)];
const USER_VALUES = "/api/v2/admin/users/1/settings/values";
const problem = (status: number) =>
  new Response(JSON.stringify({ type: "about:blank", title: "Refused", status }), {
    status,
    headers: { "Content-Type": "application/problem+json" },
  });

it("shows a preset and the move it took back, sent as one batch, before any refetch", async () => {
  const { pickTop, shown, sent } = await openSubtitles(
    (method) => (method === "PUT" ? new Response(null, { status: 204 }) : undefined),
    () => new Promise(() => undefined),
  );
  await act(pickTop);
  expect(sent).toEqual([`PUT ${USER_VALUES}/batch`]);
  await waitFor(() => expect(shown()).toEqual([TOP_ROW]));
});

it("shows what a server without batches kept when only the preset got through", async () => {
  let lists = 0;
  const { pickTop, shown, sent, stored } = await openSubtitles(
    (method, url) => {
      if (url.endsWith("/batch")) return problem(501);
      if (method === "PUT") return json({ ...row("small", 2, ""), value: topStyle });
      return method === "DELETE" ? problem(500) : undefined;
    },
    // The save reads the rows back; the refetch after it never answers.
    async () =>
      ++lists === 1
        ? valuesPage([{ ...stored[0], value: topStyle }, stored[1]])
        : new Promise(() => undefined),
  );
  await act(() => expect(pickTop()).rejects.toThrow("still moved"));
  expect(sent).toEqual([
    `PUT ${USER_VALUES}/batch`,
    `PUT ${USER_VALUES}/playback.subtitle_appearance`,
    `DELETE ${USER_VALUES}/player.subtitle_place`,
  ]);
  await waitFor(() =>
    expect(shown()).toEqual([TOP_ROW, ["player.subtitle_place", '{"positionY":30}']]),
  );
});

it.each([
  ["can be read back", false],
  ["cannot be read back", true],
])("builds the next edit on a preset stored without its clear, which %s", async (_what, lost) => {
  const puts: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? "GET";
      if (url.includes("/contract/capabilities")) {
        return json({ api_version: 1, manifest_revision: 40, supports_batched_effective: true });
      }
      if (method === "PUT") {
        puts.push(JSON.parse(String(init!.body)).value);
        return json({ ...row("small", 2, ""), value: puts.at(-1) });
      }
      if (method === "DELETE" || lost) return problem(500);
      const place = { ...row("", 1, ""), key: "player.subtitle_place", value: { positionY: 30 } };
      return valuesPage([{ ...row("", 2, ""), value: puts.at(-1) }, place]);
    }),
  );
  function Editor() {
    const save = useChangeAdminDeviceSubtitles();
    return createElement(AdminSubtitleAppearanceDialog, {
      setting: {
        user_id: 1,
        profile_id: "profile-a",
        device_id: "device-a",
        device_name: "Living room",
        device_platform: "web",
        key: "playback.subtitle_appearance",
        value: JSON.stringify({ position: "bottom" }),
        updated_at: "",
      },
      isOverride: true,
      place: { positionY: 30 },
      onClose: vi.fn(),
      onReset: vi.fn(),
      onSave: (_setting, change) =>
        save.mutateAsync({ userId: 1, profileId: "profile-a", deviceId: "device-a", change }),
    });
  }
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(createElement(QueryClientProvider, { client }, createElement(Editor)));
  await screen.findByRole("button", { name: "Move up" });
  fireEvent.click(screen.getByRole("radio", { name: "Top" }));
  await waitFor(() => expect(puts).toEqual([{ position: "top" }]));
  await screen.findByText("Changes saved automatically");
  fireEvent.click(screen.getByRole("radio", { name: "Small" }));
  await waitFor(() => expect(puts[1]).toEqual({ position: "top", fontSize: "small" }));
});
