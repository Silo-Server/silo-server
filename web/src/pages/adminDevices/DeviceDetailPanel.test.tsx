import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { DeviceDetailPanel } from "./DeviceDetailPanel";

vi.mock("@/hooks/queries/admin/users", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/admin/users")>()),
  useAdminDevices: () => ({ data: [] }),
  useAdminDeviceDetail: (_userId: number, deviceId: string) => ({
    data: {
      user_id: 7,
      username: "Taylor",
      device_id: deviceId,
      device_name: "Living Room TV",
      device_platform: "tvOS",
      last_updated: "2026-12-01T00:00:00Z",
      profiles: [
        { profile_id: "profile-1", profile_name: "Taylor" },
        { profile_id: "profile-2", profile_name: "Alex" },
      ],
    },
  }),
}));

vi.mock("@/hooks/queries/settingValues", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/settingValues")>()),
  useSettingsCapabilities: () => ({ data: { manifest_revision: 32 } }),
}));

beforeEach(() => {
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-1");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
});

afterEach(() => vi.unstubAllGlobals());

const brightness = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;

function setupPanel(
  readSettings: () => Response | Promise<Response>,
  deleteSetting: () => Promise<Response>,
) {
  const user = userEvent.setup();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input instanceof Request ? input.url : input);
      const method = init?.method ?? (input instanceof Request ? input.method : "GET");
      if (method === "DELETE") return deleteSetting();
      if (!url.includes("/settings/values")) {
        return Response.json({ items: [], page: { has_more: false } });
      }
      return readSettings();
    }),
  );
  const view = (deviceId: string) => (
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <DeviceDetailPanel
          key={deviceId}
          userId={7}
          deviceId={deviceId}
          initialProfileId="profile-1"
          anomaly={null}
          defaultShowAllSettings
        />
      </MemoryRouter>
    </QueryClientProvider>
  );
  const { rerender } = render(view("living-room"));
  return { user, client, showDevice: (deviceId: string) => rerender(view(deviceId)) };
}

function storedSettingsResponse() {
  return Response.json({
    revision: 1,
    page: { has_more: false },
    items: [
      {
        key: brightness,
        scope: "profile",
        profile_id: "profile-1",
        value: { sdr: 70, hdr: 40, dolbyVision: 60 },
      },
      {
        key: brightness,
        scope: "profile_device",
        profile_id: "profile-1",
        device_id: "living-room",
        value: { sdr: 90, hdr: 28, dolbyVision: 60 },
      },
    ],
  });
}

it("dismisses the individual reset confirmation when settings fail to refresh", async () => {
  const readSettings = vi.fn(storedSettingsResponse);
  const deleteSetting = vi.fn();
  const { user, client } = setupPanel(readSettings, deleteSetting);
  await user.click(await screen.findByRole("button", { name: "Reset" }));
  expect(screen.getByRole("alertdialog")).toBeVisible();

  readSettings.mockImplementationOnce(() => new Response(null, { status: 503 }));
  await act(() => client.invalidateQueries());
  await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
  await user.click(await screen.findByRole("button", { name: "Retry" }));

  expect(await screen.findByRole("button", { name: "Reset" })).toBeEnabled();
  expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  expect(deleteSetting).not.toHaveBeenCalled();
});

it.each([
  { action: "Reset", confirm: "Reset override" },
  { action: "Reset all overrides", confirm: "Reset all" },
])("blocks brightness edits through $confirm and a panel remount", async ({ action, confirm }) => {
  let finishDelete!: (response: Response) => void;
  const deletion = new Promise<Response>((resolve) => {
    finishDelete = resolve;
  });
  const deleteSetting = vi.fn(() => deletion);
  // Keep the refetch pending to exercise the delete's update to the cache.
  const readSettings = vi
    .fn(() => new Promise<Response>(() => undefined))
    .mockImplementationOnce(async () => storedSettingsResponse());
  const { user, showDevice } = setupPanel(readSettings, deleteSetting);

  const editBrightness = () => screen.getByRole("button", { name: "Change brightness" });
  await user.click(await screen.findByRole("button", { name: action }));
  const dialog = screen.getByRole("alertdialog");
  await user.click(within(dialog).getByRole("button", { name: confirm }));
  await waitFor(() => expect(deleteSetting).toHaveBeenCalledOnce());
  expect(editBrightness()).toBeDisabled();

  showDevice("bedroom");
  expect(editBrightness()).toBeEnabled();
  showDevice("living-room");
  expect(editBrightness()).toBeDisabled();
  await user.click(screen.getByRole("tab", { name: /Alex/ }));
  expect(editBrightness()).toBeEnabled();
  await user.click(screen.getByRole("tab", { name: /Taylor/ }));
  expect(editBrightness()).toBeDisabled();

  finishDelete(new Response(null, { status: 204 }));
  await waitFor(() => expect(editBrightness()).toBeEnabled());
  await user.click(editBrightness());
  expect(screen.getByRole("spinbutton", { name: "SDR brightness" })).toHaveValue(70);
});
