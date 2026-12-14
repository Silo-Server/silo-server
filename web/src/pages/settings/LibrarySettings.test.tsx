// @vitest-environment jsdom

import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";

import LibrarySettings from "./LibrarySettings";
import { LIBRARY_PLAYBACK_KEYS } from "./libraryPlaybackPreferences";

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile" } }),
}));

vi.mock("@/hooks/queries/libraries", () => {
  const data = [{ id: 7, name: "Films", type: "movie" }];
  const prefs = { disabledLibraryIDs: [], libraryOrder: [] };
  return {
    useAvailableUserLibraries: () => ({ data }),
    useLibraryDisplayPreferences: () => prefs,
  };
});

const clear = vi.hoisted(() => vi.fn());
vi.mock("@/hooks/queries/settingValues", () => {
  const data = { "playback.subtitle_mode": { source: "profile_library", value: "off" } };
  return {
    useEffectiveSettings: ({ libraryIds }: { libraryIds?: number[] }) =>
      libraryIds ? { data } : {},
    useSetSettingValue: () => ({}),
    useClearSettingValue: () => ({ mutateAsync: clear }),
  };
});

it("resets library playback overrides added by another client after the editor loaded", async () => {
  const user = userEvent.setup();
  render(<LibrarySettings />);
  await user.click(screen.getByRole("button", { name: "Edit playback overrides" }));

  // Only the subtitle mode was visible when the editor opened.
  const stored = new Set(LIBRARY_PLAYBACK_KEYS);
  clear.mockImplementation(({ key, identity }) => {
    if (identity.scope === "profile_library" && identity.libraryId === 7) stored.delete(key);
  });
  await user.click(screen.getByRole("button", { name: "Reset to profile defaults" }));
  expect(stored.size).toBe(0);
});
