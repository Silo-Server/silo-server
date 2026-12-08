import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import { SubtitleAppearancePanel } from "./SubtitleAppearancePanel";

const { v2Mock, resetAppearance } = vi.hoisted(() => ({
  v2Mock: vi.fn(),
  resetAppearance: vi.fn(),
}));
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));
vi.mock("@/hooks/queries/subtitleAppearance", () => ({
  useSubtitleAppearanceSetting: () => ({
    appearance: DEFAULT_SUBTITLE_APPEARANCE,
    isReady: true,
    reset: resetAppearance,
  }),
}));

const brightnessKey = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const resetLabel = "Use fallback style";

beforeEach(() => {
  setAccessToken("account-token");
  setProfileId("profile-1");
  resetAppearance.mockResolvedValue(undefined);
});

afterEach(() => {
  setAccessToken(null);
  setProfileId(null);
  v2Mock.mockReset();
  resetAppearance.mockReset();
});

it("waits for brightness to load before resetting appearance and brightness", async () => {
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
    32,
  );
  const server = v2Mock.getMockImplementation()!;
  let finishRead!: () => void;
  const read = new Promise<void>((resolve) => {
    finishRead = resolve;
  });
  v2Mock.mockImplementation(async (operation, options) => {
    if (operation === "GET /api/v2/settings/values/effective") await read;
    return server(operation, options);
  });
  const { wrapper } = createHarness();
  render(<SubtitleAppearancePanel open onClose={vi.fn()} />, { wrapper });

  const reset = screen.getByRole("button", { name: resetLabel });
  expect(reset).toBeDisabled();
  expect(reset).toHaveClass("disabled:text-white/55");
  fireEvent.click(reset);
  expect(resetAppearance).not.toHaveBeenCalled();

  finishRead();
  await waitFor(() => expect(reset).toBeEnabled());
  fireEvent.click(reset);
  await waitFor(() => expect(rows).toEqual([]));
  expect(resetAppearance).toHaveBeenCalledOnce();
});
