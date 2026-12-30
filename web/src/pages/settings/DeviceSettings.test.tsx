import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router";
import { setAccessToken, setProfileId } from "@/api/client";
import { v2Problem } from "@/api/v2/problems.test-support";
import {
  createHarness,
  fakeSettingsServer,
  type StoredSettingRow,
} from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import DeviceSettings from "./DeviceSettings";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1", name: "Ada" }, isLoading: false }),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
const PLACE_KEY = SETTING_KEYS.PLAYER_SUBTITLE_PLACE;
const BATCH = "PUT /api/v2/settings/values/batch";
const PUT = "PUT /api/v2/settings/values/{key}";
const RESET_DEVICE = "DELETE /api/v2/devices/{device_id}/settings";

const CHANGE = "Change how they look";

const deviceRow = (key: StoredSettingRow["key"], value: unknown): StoredSettingRow => ({
  key,
  scope: "profile_device",
  profileId: "profile-1",
  deviceId: "device-1",
  value,
});

beforeEach(() => {
  setAccessToken("account-token");
  setProfileId("profile-1");
  window.confirm = () => true;
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
});
afterEach(() => {
  vi.unstubAllGlobals();
  setAccessToken(null);
  setProfileId(null);
  v2Mock.mockReset();
});

type Answer = (serve: () => Promise<unknown>) => Promise<unknown>;

/** The page on one device, whose requests `answers` can take over. */
async function openDevice(rows: StoredSettingRow[], answers: Record<string, Answer> = {}) {
  const stored = fakeSettingsServer(v2Mock, Object.values(SETTING_KEYS), rows, 40);
  const values = v2Mock.getMockImplementation()!;
  v2Mock.mockImplementation((operation: string, options: unknown) => {
    const serve = async () => {
      if (operation === "GET /api/v2/devices") {
        return {
          items: [
            {
              device_id: "device-1",
              device_name: "Living room",
              device_platform: "web",
              profile_id: "profile-1",
              is_current_device: true,
              last_seen_at: "2026-12-28T00:00:00Z",
              changed_count: 1,
            },
          ],
        };
      }
      if (operation === RESET_DEVICE) {
        stored.splice(0, stored.length, ...stored.filter((r) => r.scope !== "profile_device"));
        return undefined;
      }
      if (operation === "GET /api/v2/settings/contract/capabilities" || /values/.test(operation)) {
        return values(operation, options) as Promise<unknown>;
      }
      throw new TypeError("Not served");
    };
    return answers[operation]?.(serve) ?? serve();
  });
  const { wrapper: Wrapper } = createHarness();
  render(
    <Wrapper>
      <MemoryRouter>
        <DeviceSettings />
      </MemoryRouter>
    </Wrapper>,
  );
  await screen.findAllByText(CHANGE);
  return stored;
}

/** Opens the editor from the row of the place, which follows the style's. */
const placeSetting = () => {
  fireEvent.click(screen.getAllByText(CHANGE).at(-1)!);
  return within(screen.getByRole("dialog"));
};
const height = (panel: ReturnType<typeof placeSetting>) =>
  panel.getAllByRole("status")[0]!.textContent;
const close = (panel: ReturnType<typeof placeSetting>) =>
  fireEvent.click(panel.getByRole("button", { name: /close/i }));

it("reopens on a saved move, and steps on from it, when reading it back fails", async () => {
  let saved = false;
  let failedReads = 0;
  const fail: Answer = (serve) => {
    if (!saved) return serve();
    failedReads += 1;
    return Promise.reject(new TypeError("offline"));
  };
  const stored = await openDevice([deviceRow(PLACE_KEY, { positionY: 50 })], {
    "GET /api/v2/settings/values/effective": fail,
    [PUT]: async (serve) => {
      saved = true;
      return serve();
    },
  });
  let panel = placeSetting();
  fireEvent.click(panel.getByRole("button", { name: "Move up" }));
  close(panel);
  await waitFor(() => expect(stored).toEqual([deviceRow(PLACE_KEY, { positionY: 51 })]));
  await waitFor(() => expect(failedReads).toBeGreaterThan(0));
  panel = placeSetting();
  expect(height(panel)).toBe("51");
  fireEvent.click(panel.getByRole("button", { name: "Move up" }));
  close(panel);
  await waitFor(() => expect(stored).toEqual([deviceRow(PLACE_KEY, { positionY: 52 })]));
});

it.each([
  ["the whole device", () => screen.getByText("Use profile settings")],
  ["the place", () => screen.getByText("Use your setting")],
])("resets %s only after a move still being saved", async (_what, button) => {
  let land!: () => void;
  const landing = new Promise<void>((resolve) => (land = resolve));
  const order: string[] = [];
  const reset: Answer = (serve) => {
    order.push("reset");
    return serve();
  };
  const stored = await openDevice([deviceRow(PLACE_KEY, { positionY: 50 })], {
    [PUT]: async (serve) => {
      await landing;
      order.push("saved");
      return serve();
    },
    [RESET_DEVICE]: reset,
    "DELETE /api/v2/settings/values/{key}": reset,
  });
  const panel = placeSetting();
  fireEvent.click(panel.getByRole("button", { name: "Move up" }));
  close(panel);
  await waitFor(() => expect(v2Mock).toHaveBeenCalledWith(PUT, expect.anything()));
  await act(async () => fireEvent.click(button()));
  await act(async () => land());
  await waitFor(() => expect(stored).toEqual([]));
  expect(order).toEqual(["saved", "reset"]);
});

it("sends nothing to the profile switched to while a preset was being saved", async () => {
  const move = deviceRow(PLACE_KEY, { positionY: 50 });
  const stored = await openDevice([move], {
    [BATCH]: () => Promise.reject(v2Problem(501, "unsupported", "No batches")),
    [PUT]: async (serve) => {
      setProfileId("profile-2");
      return serve();
    },
  });
  const panel = placeSetting();
  fireEvent.click(panel.getByRole("radio", { name: "Top" }));
  await waitFor(() => expect(stored).toHaveLength(2));
  await panel.findByText("Changes saved automatically");
  expect(stored).toEqual([move, deviceRow(KEY, expect.objectContaining({ position: "top" }))]);
  const writes = v2Mock.mock.calls.filter(([operation]) => /^(PUT|DELETE)/.test(operation));
  for (const [, options] of writes) {
    expect(options.profileContext).toMatchObject({ profileId: "profile-1" });
  }
});

it.each([
  ["can be read back", false],
  ["cannot be read back", true],
])("builds the next edit on a preset stored without its clear, which %s", async (_what, lost) => {
  const move = deviceRow(PLACE_KEY, { positionY: 50 });
  let partial = false;
  const stored = await openDevice([deviceRow(KEY, { position: "bottom" }), move], {
    [BATCH]: () => Promise.reject(v2Problem(501, "unsupported", "No batches")),
    "DELETE /api/v2/settings/values/{key}": () => {
      partial = true;
      return Promise.reject(v2Problem(500, "internal", "Failed"));
    },
    "GET /api/v2/settings/values/effective": (serve) =>
      partial && lost ? Promise.reject(new TypeError("offline")) : serve(),
  });
  const panel = placeSetting();
  fireEvent.click(panel.getByRole("radio", { name: "Top" }));
  await waitFor(() => expect(partial).toBe(true));
  await panel.findByText("Changes saved automatically");
  expect(height(panel)).toBe("50");
  fireEvent.click(panel.getByRole("radio", { name: "Small" }));
  const style = expect.objectContaining({ fontSize: "small", position: "top" });
  await waitFor(() => expect(stored).toEqual([deviceRow(KEY, style), move]));
});
