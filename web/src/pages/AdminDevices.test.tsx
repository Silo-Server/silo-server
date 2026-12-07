import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import AdminDevices from "./AdminDevices";

const mocks = vi.hoisted(() => ({
  manifestRevision: 32,
  save: vi.fn(),
}));

vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingsCapabilities: () => ({ data: { manifest_revision: mocks.manifestRevision } }),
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
  useAdminDeviceOverrides: () => ({ data: [] }),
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

function renderDevice() {
  return render(
    <MemoryRouter initialEntries={["/admin/devices/7/living-room"]}>
      <Routes>
        <Route path="/admin/devices/:userId/:deviceId" element={<AdminDevices />} />
      </Routes>
    </MemoryRouter>,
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
    mocks.save.mockReset();
    mocks.save.mockResolvedValue(undefined);
  });

  afterEach(() => vi.unstubAllGlobals());

  it("omits the synthetic brightness row on revision 31", () => {
    mocks.manifestRevision = 31;
    renderDevice();

    expect(screen.queryByText("Subtitle brightness")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Change brightness" })).not.toBeInTheDocument();
  });

  it("edits an inherited value in a dedicated dialog and creates the device override", async () => {
    const user = userEvent.setup();
    renderDevice();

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
});
