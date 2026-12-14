import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { V2Result } from "@/api/v2/request";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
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
  appearance: Partial<SubtitleAppearance> = { fontSize: "large" },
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
          value: appearanceCustomized ? appearance : {},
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

async function renderPalettes(appearance: Partial<SubtitleAppearance> = {}) {
  serveCustomizedSubtitles(32, {}, appearance);
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  await waitFor(() => expect(screen.getByRole("button", { name: resetLabel })).toBeEnabled());
}

it("exposes selected state on all three color palettes as radiogroups", async () => {
  await renderPalettes({
    fontColor: "#FACC15",
    textOutline: true,
    textOutlineColor: "#ef4444",
    backgroundStyle: "box",
    backgroundColor: "#1e3a5f",
  });

  const cases = [
    { group: "Font color", selected: "Yellow", unselected: "White" },
    { group: "Outline color", selected: "Red", unselected: "Black" },
    { group: "Background color", selected: "Navy", unselected: "Black" },
  ];

  for (const { group, selected, unselected } of cases) {
    const radiogroup = screen.getByRole("radiogroup", { name: group });
    const checked = within(radiogroup).getByRole("radio", { name: selected });
    const other = within(radiogroup).getByRole("radio", { name: unselected });

    expect(checked).toHaveAttribute("aria-checked", "true");
    expect(checked).toHaveAttribute("tabindex", "0");
    expect(other).toHaveAttribute("aria-checked", "false");
    expect(other).toHaveAttribute("tabindex", "-1");
  }
});

it("updates selection and roving tabindex on click and arrow keys", async () => {
  await renderPalettes();

  const fontGroup = screen.getByRole("radiogroup", { name: "Font color" });
  const white = within(fontGroup).getByRole("radio", { name: "White" });
  const yellow = within(fontGroup).getByRole("radio", { name: "Yellow" });
  const black = within(fontGroup).getByRole("radio", { name: "Black" });

  white.focus();
  fireEvent.keyDown(white, { key: "ArrowRight" });
  expect(yellow).toHaveFocus();
  expect(yellow).toHaveAttribute("aria-checked", "true");
  expect(yellow).toHaveAttribute("tabindex", "0");
  expect(white).toHaveAttribute("aria-checked", "false");
  expect(white).toHaveAttribute("tabindex", "-1");

  // Modifier chords stay out of the palette's arrow handling.
  fireEvent.keyDown(yellow, { key: "ArrowLeft", altKey: true });
  expect(yellow).toHaveAttribute("aria-checked", "true");

  // ArrowLeft wraps from the first swatch to the last.
  fireEvent.keyDown(yellow, { key: "ArrowLeft" });
  expect(white).toHaveFocus();
  fireEvent.keyDown(white, { key: "ArrowLeft" });
  expect(black).toHaveFocus();
  expect(black).toHaveAttribute("aria-checked", "true");

  // ArrowDown wraps from the last swatch back to the first.
  fireEvent.keyDown(black, { key: "ArrowDown" });
  expect(white).toHaveFocus();
  expect(white).toHaveAttribute("aria-checked", "true");

  // Background color palette also supports click and keyboard navigation.
  const bgGroup = screen.getByRole("radiogroup", { name: "Background color" });
  const bgBlack = within(bgGroup).getByRole("radio", { name: "Black" });
  const bgDarkGray = within(bgGroup).getByRole("radio", { name: "Dark Gray" });
  const bgNavy = within(bgGroup).getByRole("radio", { name: "Navy" });
  fireEvent.click(bgDarkGray);
  expect(bgDarkGray).toHaveAttribute("aria-checked", "true");
  expect(bgBlack).toHaveAttribute("aria-checked", "false");
  fireEvent.keyDown(bgDarkGray, { key: "ArrowRight" });
  expect(bgNavy).toHaveFocus();
  expect(bgNavy).toHaveAttribute("aria-checked", "true");
});

it("supports keyboard navigation on Outline color when enabled", async () => {
  await renderPalettes({
    textOutline: true,
    textOutlineColor: "#000000",
  });

  const outlineGroup = screen.getByRole("radiogroup", { name: "Outline color" });
  const outlineBlack = within(outlineGroup).getByRole("radio", { name: "Black" });
  const outlineWhite = within(outlineGroup).getByRole("radio", { name: "White" });

  outlineBlack.focus();
  fireEvent.keyDown(outlineBlack, { key: "ArrowRight" });
  expect(outlineWhite).toHaveFocus();
  expect(outlineWhite).toHaveAttribute("aria-checked", "true");
  expect(outlineBlack).toHaveAttribute("aria-checked", "false");
});

it("keeps disabled palettes non-interactive while still exposing the checked swatch", async () => {
  await renderPalettes({
    textOutline: false,
    backgroundStyle: "none",
    textOutlineColor: "#000000",
    backgroundColor: "#374151",
  });

  const outlineGroup = screen.getByRole("radiogroup", { name: "Outline color" });
  const outlineBlack = within(outlineGroup).getByRole("radio", { name: "Black" });
  expect(outlineBlack).toBeDisabled();
  expect(outlineBlack).toHaveAttribute("aria-checked", "true");

  const bgGroup = screen.getByRole("radiogroup", { name: "Background color" });
  const bgDarkGray = within(bgGroup).getByRole("radio", { name: "Dark Gray" });
  expect(bgDarkGray).toBeDisabled();
  expect(bgDarkGray).toHaveAttribute("aria-checked", "true");
});

it("reverses horizontal arrow navigation in RTL direction", async () => {
  await renderPalettes();

  const fontGroup = screen.getByRole("radiogroup", { name: "Font color" });
  const white = within(fontGroup).getByRole("radio", { name: "White" });
  const yellow = within(fontGroup).getByRole("radio", { name: "Yellow" });

  // jsdom does not inherit computed `direction` from an ancestor `dir`
  // attribute onto descendant controls, so set it directly on the swatches
  // where `readingArrowKey` inspects `getComputedStyle(event.currentTarget)`.
  white.style.direction = "rtl";
  yellow.style.direction = "rtl";

  white.focus();
  fireEvent.keyDown(white, { key: "ArrowLeft" });
  expect(yellow).toHaveFocus();
  expect(yellow).toHaveAttribute("aria-checked", "true");
  expect(white).toHaveAttribute("aria-checked", "false");

  fireEvent.keyDown(yellow, { key: "ArrowRight" });
  expect(white).toHaveFocus();
  expect(white).toHaveAttribute("aria-checked", "true");
  expect(yellow).toHaveAttribute("aria-checked", "false");
});
