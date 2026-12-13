import { describe, expect, it } from "vitest";

import type { EffectiveSettingsMap } from "@/hooks/queries/settingValues";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { settingUnsetLabel } from "@/lib/settingsText";

import {
  INHERIT_VALUE,
  NONE_VALUE,
  buildLibraryPlaybackMutations,
  buildLibraryPlaybackSummaryFromState,
  createLibraryPlaybackEditorState,
  getProfileDefaultLanguageHint,
} from "./libraryPlaybackPreferences";

function libraryAudio(value: string | null): EffectiveSettingsMap {
  return {
    [SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE]: { value, source: "profile_library" },
  } as unknown as EffectiveSettingsMap;
}

// An unset audio language plays each title's original language, and a library
// can choose it explicitly over the profile's language. Roku writes the same
// choice as x-silo-original, which must read as that same unset row.
const originalLanguage = () =>
  settingUnsetLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE]);

describe("library audio language: Original language", () => {
  it.each([null, "x-silo-original", "original"])(
    "reads a library row of %s as the Original language choice",
    (stored) => {
      const state = createLibraryPlaybackEditorState(libraryAudio(stored));
      expect(state.audioLanguage).toBe(NONE_VALUE);
      expect(buildLibraryPlaybackSummaryFromState(state)).toContain(originalLanguage());
    },
  );

  it("stores the Original language choice as null, and inherit as no row", () => {
    const base = createLibraryPlaybackEditorState(undefined);
    expect(base.audioLanguage).toBe(INHERIT_VALUE);
    const [original] = buildLibraryPlaybackMutations({ ...base, audioLanguage: NONE_VALUE });
    expect(original).toEqual({ key: SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, value: null });
    const [inherit] = buildLibraryPlaybackMutations(base);
    expect(inherit).toEqual({ key: SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE });
  });

  it("names a profile default of x-silo-original as the unset row", () => {
    expect(getProfileDefaultLanguageHint("x-silo-original")).toBe(
      getProfileDefaultLanguageHint(null),
    );
    expect(getProfileDefaultLanguageHint(null)).toContain(originalLanguage());
  });
});
