import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { DEFAULT_SUBTITLE_APPEARANCE, type SubtitleAppearance } from "@/lib/subtitleAppearance";

const mocks = vi.hoisted(() => ({
  appearance: null as SubtitleAppearance | null,
  saveAppearance: vi.fn(),
  resetAppearance: vi.fn(),
}));

vi.mock("@/hooks/queries/subtitleAppearance", () => ({
  useSubtitleAppearanceSetting: () => ({
    appearance: mocks.appearance ?? DEFAULT_SUBTITLE_APPEARANCE,
    isCustomized: false,
    save: mocks.saveAppearance,
    reset: mocks.resetAppearance,
    isSaving: false,
  }),
}));

vi.mock("@/hooks/queries/subtitleSync", () => ({
  SUBTITLE_SYNC_MAX_MS: 5000,
  useSubtitleSyncSetting: () => ({
    offsetMs: 0,
    isLoaded: true,
    isSaving: false,
    save: vi.fn().mockResolvedValue(undefined),
  }),
}));

vi.mock("@/hooks/queries/settingValues", () => ({
  useEffectiveSettings: () => ({ data: undefined }),
}));

vi.mock("@/hooks/queries/profileDefaults", () => ({
  useProfileDefaultWriter: () => ({
    save: vi.fn().mockResolvedValue(undefined),
    reset: vi.fn().mockResolvedValue(undefined),
    isSaving: false,
  }),
}));

vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}));

import SubtitleAppearanceSettings from "./SubtitleAppearanceSettings";

class MockResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}

describe("SubtitleAppearanceSettings color palettes", () => {
  beforeEach(() => {
    vi.stubGlobal("ResizeObserver", MockResizeObserver);
    mocks.appearance = { ...DEFAULT_SUBTITLE_APPEARANCE };
    mocks.saveAppearance.mockReset().mockResolvedValue(undefined);
    mocks.resetAppearance.mockReset().mockResolvedValue(undefined);
  });

  afterEach(cleanup);

  it("exposes selected state on all three color palettes as radiogroups", () => {
    mocks.appearance = {
      ...DEFAULT_SUBTITLE_APPEARANCE,
      fontColor: "#FACC15",
      textOutline: true,
      textOutlineColor: "#ef4444",
      backgroundStyle: "box",
      backgroundColor: "#1e3a5f",
    };

    render(<SubtitleAppearanceSettings />);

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

  it("updates selection and roving tabindex on click and arrow keys", () => {
    render(<SubtitleAppearanceSettings />);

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

  it("supports keyboard navigation on Outline color when enabled", () => {
    mocks.appearance = {
      ...DEFAULT_SUBTITLE_APPEARANCE,
      textOutline: true,
      textOutlineColor: "#000000",
    };

    render(<SubtitleAppearanceSettings />);

    const outlineGroup = screen.getByRole("radiogroup", { name: "Outline color" });
    const outlineBlack = within(outlineGroup).getByRole("radio", { name: "Black" });
    const outlineWhite = within(outlineGroup).getByRole("radio", { name: "White" });

    outlineBlack.focus();
    fireEvent.keyDown(outlineBlack, { key: "ArrowRight" });
    expect(outlineWhite).toHaveFocus();
    expect(outlineWhite).toHaveAttribute("aria-checked", "true");
    expect(outlineBlack).toHaveAttribute("aria-checked", "false");
  });

  it("keeps disabled palettes non-interactive while still exposing the checked swatch", () => {
    mocks.appearance = {
      ...DEFAULT_SUBTITLE_APPEARANCE,
      textOutline: false,
      backgroundStyle: "none",
      textOutlineColor: "#000000",
      backgroundColor: "#374151",
    };

    render(<SubtitleAppearanceSettings />);

    const outlineGroup = screen.getByRole("radiogroup", { name: "Outline color" });
    const outlineBlack = within(outlineGroup).getByRole("radio", { name: "Black" });
    expect(outlineBlack).toBeDisabled();
    expect(outlineBlack).toHaveAttribute("aria-checked", "true");

    const bgGroup = screen.getByRole("radiogroup", { name: "Background color" });
    const bgDarkGray = within(bgGroup).getByRole("radio", { name: "Dark Gray" });
    expect(bgDarkGray).toBeDisabled();
    expect(bgDarkGray).toHaveAttribute("aria-checked", "true");
  });
});
