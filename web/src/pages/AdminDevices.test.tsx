import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import AdminDevices from "./AdminDevices";

const mocks = vi.hoisted(() => ({
  manifestRevision: 32 as number | undefined,
  capabilitiesError: false,
  refetchCapabilities: vi.fn(),
  settingsState: "ready" as "loading" | "paused" | "error" | "ready",
  refetchSettings: vi.fn(),
  overrides: [] as import("@/hooks/queries/admin/users").AdminDeviceSetting[],
  inheritedBrightness: '{"sdr":90,"hdr":40,"dolbyVision":60}',
  resetProfile: vi.fn(),
  clearLimit: vi.fn(),
  save: vi.fn(),
}));

vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingsCapabilities: () => ({
    data:
      mocks.manifestRevision === undefined
        ? undefined
        : { manifest_revision: mocks.manifestRevision },
    isError: mocks.capabilitiesError,
    refetch: mocks.refetchCapabilities,
  }),
}));

vi.mock("@/hooks/queries/admin/userActivity", () => ({
  useAdminUserDevices: () => ({ data: [] }),
}));

vi.mock("@/hooks/queries/admin/deviceAccounts", () => ({
  useAdminDeviceAccounts: () => ({ data: undefined, isError: true }),
}));

vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminDevices: () => ({ data: [] }),
  useAdminDeviceDetail: () => ({
    data: {
      user_id: 7,
      username: "Taylor",
      device_id: "living-room",
      device_name: "Living Room TV",
      device_platform: "tvOS",
      last_updated: "2026-12-01T00:00:00Z",
      profiles: [{ profile_id: "profile-1", profile_name: "Taylor" }],
      connections: [
        {
          id: "local-connection",
          connection: "local",
          learned_limit: { kbps: 25000, expires_at: "2026-12-08T00:00:00Z" },
        },
      ],
    },
  }),
  useAdminDeviceOverrides: () => ({
    data: mocks.overrides,
    isLoading: mocks.settingsState === "loading",
    isError: mocks.settingsState === "error",
  }),
  useAdminUserSettings: () => ({
    data:
      mocks.settingsState === "ready"
        ? [
            {
              key: "playback.subtitle_brightness",
              profile_id: "profile-1",
              scope: "profile",
              value: mocks.inheritedBrightness,
            },
          ]
        : [],
    isPending: mocks.settingsState === "loading" || mocks.settingsState === "paused",
    isError: mocks.settingsState === "error",
    refetch: mocks.refetchSettings,
  }),
  useUpdateAdminUserDeviceSetting: () => ({ mutateAsync: mocks.save }),
  useDeleteAdminUserDeviceSetting: () => ({}),
  useDeleteAllAdminUserDeviceSettingsForDevice: () => ({
    mutate: mocks.resetProfile,
  }),
  useResetAdminDeviceLearnedLimit: () => ({ mutate: mocks.clearLimit }),
}));

let client: QueryClient;

function DeviceRoute() {
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/admin/devices/7/living-room"]}>
        <Routes>
          <Route path="/admin/devices/:userId/:deviceId" element={<AdminDevices />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

describe("Admin device brightness overrides", () => {
  beforeEach(() => {
    client = new QueryClient();
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    mocks.manifestRevision = 32;
    mocks.capabilitiesError = false;
    mocks.refetchCapabilities.mockReset();
    mocks.settingsState = "ready";
    mocks.refetchSettings.mockReset();
    mocks.overrides = [];
    mocks.inheritedBrightness = '{"sdr":90,"hdr":40,"dolbyVision":60}';
    mocks.resetProfile.mockReset();
    mocks.clearLimit.mockReset();
    mocks.save.mockReset();
    mocks.save.mockResolvedValue(undefined);
  });

  afterEach(() => vi.unstubAllGlobals());

  it("omits the synthetic brightness row on revision 31", () => {
    mocks.manifestRevision = 31;
    render(<DeviceRoute />);

    expect(screen.queryByText("Subtitle brightness")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();
  });

  it("preserves refreshed inherited ranges when saving a brightness edit", async () => {
    const user = userEvent.setup();
    const { rerender } = render(<DeviceRoute />);

    await user.click(screen.getByRole("button", { name: "Change brightness" }));
    const dialog = screen.getByRole("dialog", { name: "Subtitle brightness" });
    expect(within(dialog).queryByRole("textbox")).not.toBeInTheDocument();
    const hdr = within(dialog).getByRole("spinbutton", { name: "HDR brightness" });
    expect(hdr).toHaveValue(40);
    await user.clear(hdr);
    await user.type(hdr, "35");
    await user.tab();
    mocks.inheritedBrightness = '{"sdr":70,"hdr":40,"dolbyVision":60}';
    rerender(<DeviceRoute />);
    await user.click(within(dialog).getByRole("button", { name: "Save" }));

    expect(mocks.save).toHaveBeenCalledWith({
      userId: 7,
      profileId: "profile-1",
      deviceId: "living-room",
      key: "playback.subtitle_brightness",
      value: '{"sdr":70,"hdr":35,"dolbyVision":60}',
    });
  });

  it("waits for the stored settings when their first read pauses or fails", async () => {
    const user = userEvent.setup();
    mocks.settingsState = "paused";
    const { rerender } = render(<DeviceRoute />);

    expect(screen.getByRole("heading", { name: "Living Room TV" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();

    mocks.settingsState = "error";
    rerender(<DeviceRoute />);
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(mocks.refetchSettings).toHaveBeenCalledOnce();

    mocks.settingsState = "ready";
    rerender(<DeviceRoute />);
    await user.click(screen.getByRole("button", { name: "Change brightness" }));
    expect(screen.getByRole("spinbutton", { name: "SDR brightness" })).toHaveValue(90);
  });

  it("waits for capabilities, offers a retry on failure, and shows the stored override after retry", async () => {
    const user = userEvent.setup();
    mocks.manifestRevision = undefined;
    mocks.overrides = [
      {
        user_id: 7,
        key: "playback.subtitle_brightness",
        profile_id: "profile-1",
        device_id: "living-room",
        device_name: "Living Room TV",
        device_platform: "tvOS",
        updated_at: "2026-12-01T00:00:00Z",
        value: '{"sdr":90,"hdr":28,"dolbyVision":60}',
      },
    ];
    const { rerender } = render(<DeviceRoute />);
    expect(screen.getByRole("heading", { name: "Living Room TV" })).toBeVisible();
    expect(screen.getByRole("button", { name: "Clear limit" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();

    mocks.capabilitiesError = true;
    rerender(<DeviceRoute />);
    expect(screen.getByRole("alert")).toHaveTextContent("Couldn't load this device's settings");
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Clear limit" }));
    expect(mocks.clearLimit).toHaveBeenCalledWith({
      userId: 7,
      deviceId: "living-room",
      connectionId: "local-connection",
    });
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(mocks.refetchCapabilities).toHaveBeenCalledOnce();

    mocks.manifestRevision = 32;
    mocks.capabilitiesError = false;
    rerender(<DeviceRoute />);
    await user.click(screen.getByRole("button", { name: "Change brightness" }));
    expect(screen.getByRole("spinbutton", { name: "HDR brightness" })).toHaveValue(28);
  });
  it("dismisses the reset all confirmation when settings become unavailable", async () => {
    const user = userEvent.setup();
    mocks.overrides = [
      {
        user_id: 7,
        key: "playback.subtitle_brightness",
        profile_id: "profile-1",
        device_id: "living-room",
        device_name: "Living Room TV",
        device_platform: "tvOS",
        updated_at: "2026-12-01T00:00:00Z",
        value: '{"sdr":90,"hdr":28,"dolbyVision":60}',
      },
    ];
    const { rerender } = render(<DeviceRoute />);
    await user.click(screen.getByRole("button", { name: "Reset all overrides" }));
    expect(screen.getByRole("alertdialog")).toBeVisible();

    mocks.settingsState = "error";
    rerender(<DeviceRoute />);
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(mocks.resetProfile).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(mocks.refetchSettings).toHaveBeenCalledOnce();

    mocks.settingsState = "ready";
    rerender(<DeviceRoute />);
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Reset all overrides" })).toBeEnabled();
  });
});
