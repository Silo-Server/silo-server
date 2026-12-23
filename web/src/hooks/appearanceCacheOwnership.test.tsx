import { act, render } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { appearanceCache, storage } from "@/utils/storage";
import { SETTING_KEYS } from "@/lib/settingsContract";

const mocks = vi.hoisted(() => ({
  useOptionalAuth: vi.fn(),
  useEffectiveSettings: vi.fn(),
  mutate: vi.fn(),
  clearMutate: vi.fn(),
}));

vi.mock("@/hooks/useAuth", () => ({
  useOptionalAuth: () => mocks.useOptionalAuth(),
}));

vi.mock("@/hooks/queries/settingValues", async (importOriginal) => ({
  // The real failure classification, which decides how a failed save settles.
  isDefinitiveSettingMutationRejection: (
    await importOriginal<typeof import("@/hooks/queries/settingValues")>()
  ).isDefinitiveSettingMutationRejection,
  useEffectiveSettings: (options?: { keys?: readonly string[]; enabled?: boolean }) =>
    mocks.useEffectiveSettings(options),
  useSetSettingValue: () => ({ mutate: mocks.mutate, mutateAsync: mocks.mutate, isPending: false }),
  useClearSettingValue: () => ({
    mutate: mocks.clearMutate,
    mutateAsync: mocks.clearMutate,
    isPending: false,
  }),
}));

import { ThemeProvider, useTheme } from "./useTheme";

const KEYS = storage.KEYS;

type Captured = ReturnType<typeof useTheme>;

function Probe({ onRender }: { onRender: (captured: Captured) => void }) {
  onRender(useTheme());
  return null;
}

/**
 * Renders the appearance provider and keeps returning the latest captured
 * values, so a test can change the signed-in identity and re-render the same
 * tree — the account or profile switch a running SPA actually performs.
 */
function renderAppearance() {
  const latest: { current: Captured | null } = { current: null };
  // A fresh element each time: re-rendering the identical element reference
  // lets React bail out, which would silently skip the identity change.
  const tree = () => (
    <ThemeProvider>
      <Probe
        onRender={(next) => {
          latest.current = next;
        }}
      />
    </ThemeProvider>
  );
  const { rerender } = render(tree());
  if (!latest.current) throw new Error("probe never rendered");
  return {
    get captured(): Captured {
      if (!latest.current) throw new Error("probe never rendered");
      return latest.current;
    },
    rerender: () => rerender(tree()),
  };
}

/** Everything the given identity (`user:profile`) left behind on this browser. */
function seedAppearance(owner: string): void {
  appearanceCache.set(KEYS.UI_TEXT_SCALE, "large", owner);
  appearanceCache.set(KEYS.UI_TEXT_WEIGHT, "strong", owner);
  appearanceCache.set(KEYS.UI_HIGH_CONTRAST, "true", owner);
}

/** Everything account 1's first profile left behind on this browser. */
function seedAccountOneAppearance(): void {
  seedAppearance("1:p1");
}

function signedInAs(id: number, profileId = "p1"): void {
  mocks.useOptionalAuth.mockReturnValue({
    loading: false,
    user: { id },
    profile: { id: profileId },
  });
}

/**
 * Build a canonical effective-settings answer: each entry carries the scope it
 * resolved from, and `source: "default"` marks a value nobody stored.
 */
function effectiveAnswer(values: Record<string, { value: unknown; source?: string }>): {
  data: Record<string, { key: string; value: unknown; source: string }>;
  fetchStatus: "idle";
} {
  const data: Record<string, { key: string; value: unknown; source: string }> = {};
  for (const [key, entry] of Object.entries(values)) {
    data[key] = { key, value: entry.value, source: entry.source ?? "profile" };
  }
  // A settled read, as the query reports once it has an answer.
  return { data, fetchStatus: "idle" };
}

function expectDefaults(captured: Captured): void {
  expect(captured.textScale).toBe("default");
  expect(captured.textWeight).toBe("default");
  expect(captured.highContrast).toBe(false);
}

function expectSeeded(captured: Captured): void {
  expect(captured.textScale).toBe("large");
  expect(captured.textWeight).toBe("strong");
  expect(captured.highContrast).toBe(true);
}

describe("appearance cache ownership", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    localStorage.clear();
    mocks.useEffectiveSettings.mockReturnValue({ data: {} });
  });

  it("does not apply another account's cached appearance", () => {
    seedAccountOneAppearance();
    signedInAs(2);

    expectDefaults(renderAppearance().captured);
  });

  it("keeps the warm start for the profile that stored it", () => {
    seedAccountOneAppearance();
    signedInAs(1);

    expectSeeded(renderAppearance().captured);
  });

  it("stops painting the previous account when the signed-in account changes", () => {
    seedAccountOneAppearance();
    signedInAs(1);

    const view = renderAppearance();
    expectSeeded(view.captured);

    act(() => {
      signedInAs(2);
      view.rerender();
    });

    expectDefaults(view.captured);
  });

  it("stops painting the previous profile when switching profiles on one account", () => {
    seedAccountOneAppearance();
    signedInAs(1, "p1");

    const view = renderAppearance();
    expectSeeded(view.captured);

    act(() => {
      signedInAs(1, "p2");
      view.rerender();
    });

    expectDefaults(view.captured);
    // The sibling's warm start is untouched, and nothing leaked into p2's.
    expect(appearanceCache.get(KEYS.UI_TEXT_SCALE, "1:p1")).toBe("large");
    expect(appearanceCache.get(KEYS.UI_TEXT_SCALE, "1:p2")).toBeNull();
    expect(appearanceCache.get(KEYS.UI_HIGH_CONTRAST, "1:p2")).toBeNull();
  });

  it("clears only the current identity's warm start on an unset answer", () => {
    // The sibling's namespace is not ours to clear: the server answered about
    // this profile, and the other identity's warm start must survive for when
    // they sign back in.
    seedAppearance("1:p1");
    seedAppearance("2:p9");
    signedInAs(1, "p1");
    mocks.useEffectiveSettings.mockReturnValue(
      effectiveAnswer({
        [SETTING_KEYS.UI_TEXT_SCALE]: { value: "default", source: "default" },
      }),
    );

    renderAppearance();

    expect(appearanceCache.get(KEYS.UI_TEXT_SCALE, "1:p1")).toBeNull();
    expect(appearanceCache.get(KEYS.UI_TEXT_SCALE, "2:p9")).toBe("large");
  });

  it("does not leak one profile's mirrored server values to a sibling profile", () => {
    signedInAs(1, "p1");
    mocks.useEffectiveSettings.mockReturnValue(
      effectiveAnswer({ [SETTING_KEYS.UI_TEXT_SCALE]: { value: "x-large" } }),
    );

    const view = renderAppearance();
    expect(view.captured.textScale).toBe("x-large");

    // p2 has no stored settings of their own; the server resolves defaults.
    act(() => {
      signedInAs(1, "p2");
      mocks.useEffectiveSettings.mockReturnValue({ data: {} });
      view.rerender();
    });

    expect(view.captured.textScale).toBe("default");
    expect(appearanceCache.get(KEYS.UI_TEXT_SCALE, "1:p1")).toBe("x-large");
    expect(appearanceCache.get(KEYS.UI_TEXT_SCALE, "1:p2")).toBeNull();
  });
});
