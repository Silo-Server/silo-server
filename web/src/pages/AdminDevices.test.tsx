import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import AdminDevices from "./AdminDevices";

const mocks = vi.hoisted(() => ({
  manifestRevision: 32 as number | undefined,
  capabilitiesError: false,
  refetchCapabilities: vi.fn(),
  overrides: [] as import("@/hooks/queries/admin/users").AdminDeviceSetting[],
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
    },
  }),
  useAdminDeviceOverrides: () => ({ data: mocks.overrides }),
  useAdminUserSettings: () => ({
    data: [
      {
        key: "playback.subtitle_brightness",
        profile_id: "profile-1",
        scope: "profile",
        value: '{"sdr":90,"hdr":40,"dolbyVision":60}',
      },
    ],
  }),
  useUpdateAdminUserDeviceSetting: () => ({ mutateAsync: mocks.save }),
  useDeleteAdminUserDeviceSetting: () => ({}),
  useDeleteAllAdminUserDeviceSettingsForDevice: () => ({}),
}));

vi.mock("@/components/admin/DeviceConnections", () => ({
  DeviceConnections: () => null,
}));

function DeviceRoute() {
  return (
    <MemoryRouter initialEntries={["/admin/devices/7/living-room"]}>
      <Routes>
        <Route path="/admin/devices/:userId/:deviceId" element={<AdminDevices />} />
      </Routes>
    </MemoryRouter>
  );
}

describe("Admin device brightness overrides", () => {
  beforeEach(() => {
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
    mocks.overrides = [];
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

  it("edits an inherited value in a dedicated dialog and creates the device override", async () => {
    const user = userEvent.setup();
    render(<DeviceRoute />);

    await user.click(screen.getByRole("button", { name: "Change brightness" }));
    const dialog = screen.getByRole("dialog", { name: "Subtitle brightness" });
    expect(within(dialog).queryByRole("textbox")).not.toBeInTheDocument();
    const hdr = within(dialog).getByRole("spinbutton", { name: "HDR brightness" });
    expect(hdr).toHaveValue(40);
    await user.clear(hdr);
    await user.type(hdr, "35");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));

    expect(mocks.save).toHaveBeenCalledWith({
      userId: 7,
      profileId: "profile-1",
      deviceId: "living-room",
      key: "playback.subtitle_brightness",
      value: '{"sdr":90,"hdr":35,"dolbyVision":60}',
    });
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
    expect(screen.queryByText("Living Room TV")).not.toBeInTheDocument();

    mocks.capabilitiesError = true;
    rerender(<DeviceRoute />);
    expect(screen.getByRole("alert")).toHaveTextContent("Couldn't load this device's settings");
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(mocks.refetchCapabilities).toHaveBeenCalledOnce();

    mocks.manifestRevision = 32;
    mocks.capabilitiesError = false;
    rerender(<DeviceRoute />);
    await user.click(screen.getByRole("button", { name: "Change brightness" }));
    expect(screen.getByRole("spinbutton", { name: "HDR brightness" })).toHaveValue(28);
  });
});
