import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { V2Result } from "@/api/v2/request";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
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

function serveCustomizedSubtitles(revision: number, readBrightness = () => Promise.resolve()) {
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
      if (options.query.keys.includes(brightnessKey)) await readBrightness();
      const effective: V2Result<"GET /api/v2/settings/values/effective"> = await server(
        operation,
        options,
      );
      if (appearanceCustomized) {
        effective.items.push({
          key: appearanceKey,
          value: { fontSize: "large" },
          source: "profile",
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

it("resets both settings once the supported brightness has loaded", async () => {
  let finishBrightnessRead!: () => void;
  const readBrightness = new Promise<void>((resolve) => {
    finishBrightnessRead = resolve;
  });
  const rows = serveCustomizedSubtitles(32, () => readBrightness);
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });

  const reset = await screen.findByRole("button", { name: resetLabel });
  expect(reset).toBeDisabled();
  fireEvent.click(reset);
  expect(v2Mock).not.toHaveBeenCalledWith(
    "DELETE /api/v2/settings/values/{key}",
    expect.anything(),
  );

  finishBrightnessRead();
  await waitFor(() => expect(reset).toBeEnabled());
  fireEvent.click(reset);

  await waitFor(() => expect(screen.queryByRole("button", { name: resetLabel })).toBeNull());
  expect(rows).toEqual([]);
});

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

it("keeps reset disabled after a brightness read fails and enables it after retry", async () => {
  const readBrightness = vi
    .fn<() => Promise<void>>()
    .mockRejectedValueOnce(new Error("Brightness read failed"))
    .mockResolvedValue(undefined);
  serveCustomizedSubtitles(32, readBrightness);
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });

  const retry = await screen.findByRole("button", { name: "Retry" });
  const reset = screen.getByRole("button", { name: resetLabel });
  expect(reset).toBeDisabled();
  fireEvent.click(retry);
  await waitFor(() => expect(reset).toBeEnabled());
});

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
