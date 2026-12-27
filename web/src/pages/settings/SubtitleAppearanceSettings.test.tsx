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

// A server rejects a whole settings read that names a key it doesn't define.
it.each([39, 40])(
  "asks for the fallback language only from revision 40 (server %i)",
  async (revision) => {
    fakeSettingsServer(v2Mock, SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE, [], revision);
    const { wrapper } = createHarness();
    render(<SubtitleAppearanceSettings />, { wrapper });
    const requested = () =>
      v2Mock.mock.calls
        .filter(([operation]) => operation === "GET /api/v2/settings/values/effective")
        .flatMap(([, options]) => options.query.keys as string[]);
    const label = "Fallback subtitle language";

    if (revision >= 40) {
      expect(await screen.findByLabelText(label, {}, { timeout: 10_000 })).toBeInTheDocument();
      return;
    }
    // The brightness controls enable once the capabilities have been read.
    await waitFor(() => expect(requested()).toContain(SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS));
    expect(requested()).not.toContain(SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE);
    expect(screen.queryByLabelText(label)).not.toBeInTheDocument();
  },
);
