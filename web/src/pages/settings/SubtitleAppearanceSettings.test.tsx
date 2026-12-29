import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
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
  vi.restoreAllMocks();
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

/** Lays subtitle blocks out from their styles, which jsdom doesn't: a 16:9 preview, and a screen. */
function layOut(width: number, height: number) {
  vi.spyOn(window.screen, "width", "get").mockReturnValue(width);
  vi.spyOn(window.screen, "height", "get").mockReturnValue(height);
  vi.spyOn(window, "innerWidth", "get").mockReturnValue(width);
  vi.spyOn(window, "innerHeight", "get").mockReturnValue(height);
  const px = (value: string) => parseFloat(value) || 0;
  const pane = (element: HTMLElement) => {
    const box = element.parentElement?.style;
    return box?.height ? { w: px(box.width), h: px(box.height) } : { w: 640, h: 360 };
  };
  const heightOf = (stack: HTMLElement) =>
    [...stack.children].reduce(
      (sum, line) => sum + px((line as HTMLElement).style.fontSize) * 1.375 + 8,
      4 * (stack.children.length - 1),
    );
  const mock = (name: "clientWidth" | "clientHeight" | "offsetHeight" | "offsetTop") =>
    vi.spyOn(HTMLElement.prototype, name, "get");
  mock("clientWidth").mockImplementation(function (this: HTMLElement) {
    return pane(this).w;
  });
  mock("clientHeight").mockImplementation(function (this: HTMLElement) {
    return pane(this).h;
  });
  mock("offsetHeight").mockImplementation(function (this: HTMLElement) {
    return heightOf(this);
  });
  mock("offsetTop").mockImplementation(function (this: HTMLElement) {
    const { top, bottom } = this.style;
    return bottom.endsWith("px")
      ? pane(this.parentElement!).h - px(bottom) - heightOf(this)
      : px(top);
  });
}

/** Top of the text in the 640 by 360 preview, where two Large lines are 108 px high. */
function previewTop() {
  const stack = screen.getAllByTestId("subtitle-preview-stack")[0]!;
  const moved = /calc\(([\d.e-]+) \*/.exec(stack.style.transform);
  return moved ? Number(moved[1]) * (360 - 108) : stack.offsetTop;
}

// Two lines of Large text in a fullscreen player held sideways, and where the preset draws them.
it.each([
  { screen: [390, 844], position: "top", block: 66.75, top: 27.3 },
  { screen: [390, 844], position: "lower-third", block: 66.75, top: 276.45 },
  { screen: [390, 844], position: "bottom", block: 66.75, top: 295.95 },
  { screen: [844, 390], position: "bottom", block: 66.75, top: 295.95 },
  { screen: [768, 1024], position: "top", block: 91.5, top: 136.3 },
  { screen: [768, 1024], position: "lower-third", block: 91.5, top: 511.4 },
  { screen: [768, 1024], position: "bottom", block: 91.5, top: 622.7 },
  { screen: [1440, 900], position: "top", block: 119, top: 102 },
  { screen: [1440, 900], position: "lower-third", block: 119, top: 639 },
  { screen: [1440, 900], position: "bottom", block: 119, top: 718 },
  { screen: [1920, 1080], position: "top", block: 152, top: 76 },
  { screen: [1920, 1080], position: "bottom", block: 152, top: 852 },
])(
  "steps $position text from where a $screen screen draws it",
  async ({ screen: [width = 0, height = 0], position, block, top }) => {
    layOut(width, height);
    const travel = Math.min(width, height) - block;
    for (const [button, sign] of [
      ["Move up", -1],
      ["Move down", 1],
    ] as const) {
      const stored = openPage(styleRow({ position }));
      const step = await screen.findByRole("button", { name: button });
      const before = previewTop();
      fireEvent.click(step);
      const previewSteps = ((previewTop() - before) / (360 - 108)) * 100 * sign;
      expect(previewSteps).toBeGreaterThan(0.2);
      expect(previewSteps).toBeLessThan(2);
      await saveChanges();
      const { positionY } = stored.find((row) => row.key === PLACE_KEY)!.value as {
        positionY: number;
      };
      // A whole step, give or take the half that rounding to one costs.
      const steps = (((1 - positionY / 100) * travel - top) / travel) * 100 * sign;
      expect(steps).toBeGreaterThan(0.4);
      expect(steps).toBeLessThan(1.6);
      cleanup();
    }
  },
);
