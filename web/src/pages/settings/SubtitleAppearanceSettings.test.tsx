import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { V2Result } from "@/api/v2/request";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { storage } from "@/utils/storage";
import SubtitleAppearanceSettings from "./SubtitleAppearanceSettings";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));

beforeEach(() => {
  setAccessToken("account-token");
  setProfileId("profile-1");
});

afterEach(() => {
  setAccessToken(null);
  setProfileId(null);
  v2Mock.mockReset();
});

const brightnessKey = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const appearanceKey = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
const resetLabel = "Reset subtitle appearance to the default";

function serveCustomizedSubtitles(
  revision: number,
  reads: Partial<Record<typeof appearanceKey | typeof brightnessKey, () => Promise<void>>> = {},
) {
  const rows = fakeSettingsServer(
    v2Mock,
    brightnessKey,
    [
      {
        key: brightnessKey,
        scope: "profile",
        profileId: "profile-1",
        value: { sdr: 100, hdr: 40, dolbyVision: 100 },
      },
    ],
    revision,
  );
  const server = v2Mock.getMockImplementation()!;
  let appearanceCustomized = true;
  v2Mock.mockImplementation(async (operation, options) => {
    if (operation === "GET /api/v2/settings/values/effective") {
      for (const key of [appearanceKey, brightnessKey]) {
        if (options.query.keys.includes(key)) await reads[key]?.();
      }
      const effective: V2Result<"GET /api/v2/settings/values/effective"> = await server(
        operation,
        options,
      );
      if (options.query.keys.includes(appearanceKey)) {
        effective.items.push({
          key: appearanceKey,
          value: appearanceCustomized ? { fontSize: "large" } : {},
          source: appearanceCustomized ? "profile" : "default",
          constrained: false,
          definition_revision: revision,
        });
      }
      return effective;
    }
    if (
      operation === "DELETE /api/v2/settings/values/{key}" &&
      options.path.key === appearanceKey
    ) {
      appearanceCustomized = false;
      return;
    }
    return server(operation, options);
  });
  return rows;
}

it.each([appearanceKey, brightnessKey])(
  "waits for %s before resetting both settings",
  async (key) => {
    let finishRead!: () => void;
    const read = new Promise<void>((resolve) => {
      finishRead = resolve;
    });
    const rows = serveCustomizedSubtitles(32, { [key]: () => read });
    const { wrapper } = createHarness();
    render(<SubtitleAppearanceSettings />, { wrapper });

    const reset = await screen.findByRole("button", { name: resetLabel });
    expect(reset).toBeDisabled();
    fireEvent.click(reset);
    expect(v2Mock).not.toHaveBeenCalledWith(
      "DELETE /api/v2/settings/values/{key}",
      expect.anything(),
    );

    finishRead();
    await waitFor(() => expect(reset).toBeEnabled());
    fireEvent.click(reset);

    await waitFor(() => expect(screen.queryByRole("button", { name: resetLabel })).toBeNull());
    expect(rows).toEqual([]);
  },
);

it("allows appearance reset when the server does not support brightness", async () => {
  serveCustomizedSubtitles(31);
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });

  const reset = await screen.findByRole("button", { name: resetLabel });
  await waitFor(() => expect(reset).toBeEnabled());
  fireEvent.click(reset);

  await waitFor(() => expect(screen.queryByRole("button", { name: resetLabel })).toBeNull());
  expect(v2Mock).not.toHaveBeenCalledWith(
    "DELETE /api/v2/settings/values/{key}",
    expect.objectContaining({ path: { key: brightnessKey } }),
  );
});

it.each([appearanceKey, brightnessKey])(
  "can retry a failed %s read before resetting",
  async (key) => {
    const read = vi
      .fn<() => Promise<void>>()
      .mockRejectedValueOnce(new Error("Settings read failed"))
      .mockResolvedValue(undefined);
    serveCustomizedSubtitles(32, { [key]: read });
    const { wrapper } = createHarness();
    render(<SubtitleAppearanceSettings />, { wrapper });

    const retry = await screen.findByRole("button", { name: "Retry" });
    const reset = await screen.findByRole("button", { name: resetLabel });
    expect(reset).toBeDisabled();
    fireEvent.click(retry);
    await waitFor(() => expect(reset).toBeEnabled());
  },
);

it("discards unsaved brightness when the active profile changes with an identical baseline", async () => {
  fakeSettingsServer(v2Mock, SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS, [], 32);
  const { wrapper } = createHarness();
  const { rerender } = render(<SubtitleAppearanceSettings />, { wrapper });
  const hdr = await screen.findByRole("spinbutton", { name: "HDR brightness" });
  await waitFor(() => expect(hdr).toBeEnabled());
  fireEvent.change(hdr, { target: { value: "45" } });
  fireEvent.blur(hdr);
  expect(hdr).toHaveValue(45);
  expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();

  setProfileId("profile-2");
  rerender(<SubtitleAppearanceSettings />);

  const newHdr = await screen.findByRole("spinbutton", { name: "HDR brightness" });
  await waitFor(() => expect(newHdr).toBeEnabled());
  expect(newHdr).toHaveValue(100);
  const save = screen.getByRole("button", { name: "Save" });
  expect(save).toBeDisabled();
  fireEvent.click(save);
  expect(v2Mock).not.toHaveBeenCalledWith("PUT /api/v2/settings/values/{key}", expect.anything());
});

it.each([
  ["shows", true],
  ["hides", false],
])("%s the device-only note for this device's own brightness", async (_, override) => {
  const rows = serveCustomizedSubtitles(32);
  if (override) {
    rows.push({
      key: brightnessKey,
      scope: "profile_device",
      profileId: "profile-1",
      deviceId: "device-1",
      value: { sdr: 70, hdr: 90, dolbyVision: 95 },
    });
  }
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });

  await waitFor(() => expect(screen.getByRole("button", { name: resetLabel })).toBeEnabled());
  const note = screen.queryByText(/saved only on this device/);
  if (override) expect(note).toBeInTheDocument();
  else expect(note).not.toBeInTheDocument();
});

it("stops clearing a device override and avoids an error toast when switching profiles mid-save", async () => {
  const forcedKey = SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES;
  const toastError = vi.spyOn(toast, "error").mockImplementation(() => 0);
  const writes: string[] = [];
  serveCustomizedSubtitles(32);
  const server = v2Mock.getMockImplementation()!;
  v2Mock.mockImplementation(async (operation, options) => {
    if (operation === "GET /api/v2/settings/values/effective") {
      const effective: V2Result<"GET /api/v2/settings/values/effective"> = await server(
        operation,
        options,
      );
      if (options.query.keys.includes(forcedKey)) {
        effective.items.push({
          key: forcedKey,
          // Distinct from the unloaded fallback (true), so the test can wait
          // until the effective read with source: "profile_device" has landed.
          value: false,
          source: "profile_device",
          constrained: false,
          definition_revision: 32,
        });
      }
      return effective;
    }
    if (options?.path?.key === forcedKey && /^(PUT|DELETE) /.test(operation)) {
      const method = operation.split(" ")[0];
      writes.push(`${method} ${storage.get(storage.KEYS.PROFILE_ID)}`);
      if (method === "PUT") setProfileId("profile-2");
      return;
    }
    return server(operation, options);
  });

  try {
    const { wrapper } = createHarness();
    render(<SubtitleAppearanceSettings />, { wrapper });
    const forcedSwitch = await screen.findByRole("switch", { name: "Show forced subtitles" });
    await waitFor(() => expect(forcedSwitch).not.toBeChecked());
    expect(forcedSwitch).toBeEnabled();

    fireEvent.click(forcedSwitch);

    await waitFor(() => expect(writes).toEqual(["PUT profile-1"]));
    await waitFor(() => expect(forcedSwitch).toBeEnabled());
    expect(writes).toEqual(["PUT profile-1"]);
    expect(toastError).not.toHaveBeenCalled();
  } finally {
    toastError.mockRestore();
  }
});
