import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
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

it("keeps a font this page can't name when only the position is saved", async () => {
  const key = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
  const row = { key, scope: "profile", profileId: "profile-1" } as const;
  const stored = fakeSettingsServer(
    v2Mock,
    key,
    [{ ...row, value: { fontFamily: "Avenir Next", positionY: 30 } }],
    40,
  );
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  fireEvent.click(await screen.findByRole("button", { name: "Move up" }));
  const save = screen.getByRole("button", { name: /^Save/ });
  await waitFor(() => expect(save).toBeEnabled());
  fireEvent.click(save);
  await waitFor(() =>
    expect(stored[0]!.value).toEqual({ fontFamily: "Avenir Next", positionY: 31 }),
  );
});

it("resets the position of a style that holds nothing else", async () => {
  // The server refuses an empty style, so the reset has to leave something in it.
  const key = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
  const row = { key, scope: "profile", profileId: "profile-1" } as const;
  const stored = fakeSettingsServer(v2Mock, key, [{ ...row, value: { positionY: 30 } }], 40);
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  fireEvent.click(await screen.findByRole("button", { name: "Reset position" }));
  const save = screen.getByRole("button", { name: /^Save/ });
  await waitFor(() => expect(save).toBeEnabled());
  fireEvent.click(save);
  await waitFor(() =>
    expect(JSON.parse(JSON.stringify(stored[0]!.value))).toEqual({ position: "bottom" }),
  );
});
