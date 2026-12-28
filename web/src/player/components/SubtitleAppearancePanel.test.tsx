import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { SubtitleAppearancePanel } from "./SubtitleAppearancePanel";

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

const EFFECTIVE = "GET /api/v2/settings/values/effective";

async function openPanel() {
  const keys = [SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE, SETTING_KEYS.PLAYER_SUBTITLE_PLACE];
  const stored = fakeSettingsServer(v2Mock, keys.filter(Boolean), [], 40);
  render(<SubtitleAppearancePanel open onClose={vi.fn()} />, { wrapper: createHarness().wrapper });
  await screen.findByRole("button", { name: "Move up" });
  return stored;
}

it("stays on a saved move, and steps on from it, when reading it back fails", async () => {
  await openPanel();
  const serve = v2Mock.getMockImplementation()!;
  let saved = false;
  let failedReads = 0;
  v2Mock.mockImplementation((operation: string, options: unknown) => {
    if (operation === EFFECTIVE && saved) {
      failedReads++;
      return Promise.reject(new TypeError("Failed to fetch"));
    }
    if (operation.startsWith("PUT ")) saved = true;
    return serve(operation, options);
  });
  const height = () => Number(screen.getAllByRole("status")[0]!.textContent);
  const start = height();
  fireEvent.click(screen.getByRole("button", { name: "Move up" }));
  expect(height()).toBe(start + 1);
  await waitFor(() => expect(failedReads).toBeGreaterThan(0), { timeout: 3000 });
  await act(() => new Promise((resolve) => setTimeout(resolve, 20)));
  expect(height()).toBe(start + 1);
  fireEvent.click(screen.getByRole("button", { name: "Move up" }));
  expect(height()).toBe(start + 2);
});

it("offers the presets beside the steps, and picking one takes the move back", async () => {
  const stored = await openPanel();
  const preset = (name: string) => screen.getByRole("radio", { name });
  expect(preset("Bottom")).toBeChecked();
  fireEvent.click(screen.getByRole("button", { name: "Move left" }));
  expect(preset("Bottom")).not.toBeChecked();
  fireEvent.click(preset("Top"));
  expect(preset("Top")).toBeChecked();
  await waitFor(() =>
    expect(stored).toEqual([
      expect.objectContaining({ value: expect.objectContaining({ position: "top" }) }),
    ]),
  );
});
