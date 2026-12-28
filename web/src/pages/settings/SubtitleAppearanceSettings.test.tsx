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
  // jsdom has none, and an open select scrolls to its option.
  Element.prototype.scrollIntoView = vi.fn();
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

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
const PLACE_KEY = SETTING_KEYS.PLAYER_SUBTITLE_PLACE;
const styleRow = (value: unknown) =>
  ({ key: KEY, scope: "profile", profileId: "profile-1", value }) as const;
const placeRow = (value: unknown) =>
  ({
    key: PLACE_KEY,
    scope: "profile_device",
    profileId: "profile-1",
    deviceId: "device-1",
    value,
  }) as const;

function openPage(...rows: Parameters<typeof fakeSettingsServer>[2] & object) {
  const stored = fakeSettingsServer(v2Mock, [KEY, PLACE_KEY], rows, 40);
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  return stored;
}

async function saveChanges() {
  const save = screen.getByRole("button", { name: /^Save/ });
  await waitFor(() => expect(save).toBeEnabled());
  fireEvent.click(save);
  await waitFor(() => expect(save).toBeDisabled());
}

async function pick(label: string, option: string) {
  fireEvent.keyDown(await screen.findByLabelText(label), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

it("saves a move on this device and leaves the profile's style alone", async () => {
  const style = styleRow({ fontFamily: "Avenir Next" });
  const stored = openPage(style, placeRow({ positionY: 30 }));
  fireEvent.click(await screen.findByRole("button", { name: "Move up" }));
  await saveChanges();
  expect(stored).toEqual([style, placeRow({ positionY: 31 })]);
});

it("replaces a stored font this page can't name with the one shown in its place", async () => {
  const stored = fakeSettingsServer(
    v2Mock,
    KEY,
    [styleRow({ fontFamily: "Avenir Next", fontSize: "small" })],
    39,
  );
  render(<SubtitleAppearanceSettings />, { wrapper: createHarness().wrapper });
  await waitFor(() => expect(screen.getByLabelText("Font size")).toHaveTextContent("Small"));
  await pick("Font family", "Sans-serif");
  await saveChanges();
  expect(stored).toEqual([styleRow({ fontFamily: "sans-serif", fontSize: "small" })]);
});

it("takes a move back with the preset it was moved from", async () => {
  const stored = openPage(styleRow({ position: "top" }), placeRow({ positionX: 4 }));
  await waitFor(() =>
    expect(screen.getByLabelText("Subtitle position")).toHaveTextContent("Moved"),
  );
  await pick("Subtitle position", "Top");
  await saveChanges();
  expect(stored).toEqual([styleRow({ position: "top" })]);
  expect(screen.getByLabelText("Subtitle position")).toHaveTextContent("Top");
});

it("resets the position without touching a style that holds nothing else", async () => {
  const style = styleRow({ position: "top" });
  const stored = openPage(style, placeRow({ positionY: 30 }));
  await waitFor(() =>
    expect(screen.getByLabelText("Subtitle position")).toHaveTextContent("Moved"),
  );
  fireEvent.click(screen.getByRole("button", { name: "Reset position" }));
  await saveChanges();
  expect(stored).toEqual([style]);
});

it.each([
  ["another preset", "Top", "top"],
  ["the preset already selected", "Bottom", "bottom"],
])("takes back a move it could not read when %s is picked", async (_which, label, position) => {
  const stored = fakeSettingsServer(
    v2Mock,
    [KEY, PLACE_KEY],
    [styleRow({ position: "bottom" }), placeRow({ positionY: 30 })],
    40,
  );
  const serve = v2Mock.getMockImplementation()!;
  v2Mock.mockImplementation((operation: string, options?: { query?: { keys?: string[] } }) =>
    operation.endsWith("/values/effective") && options?.query?.keys?.includes(PLACE_KEY)
      ? Promise.reject(new TypeError("Failed to fetch"))
      : serve(operation, options),
  );
  // The other reads of the page are not batched with the one that fails.
  render(<SubtitleAppearanceSettings />, { wrapper: createHarness().wrapper });
  await pick("Subtitle position", label);
  await saveChanges();
  expect(stored).toEqual([styleRow({ position })]);
});
