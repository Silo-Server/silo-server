import { describe, expect, it } from "vitest";

import type { EffectiveSettingsMap } from "@/hooks/queries/settingValues";
import { namedLanguageOptionsFor } from "@/lib/languageOptions";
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
    const choice = { ...base, audioLanguage: NONE_VALUE };
    const [original] = buildLibraryPlaybackMutations(choice, base);
    expect(original).toEqual({ key: SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, value: null });
    const [inherit] = buildLibraryPlaybackMutations(base, choice);
    expect(inherit).toEqual({ key: SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE });
  });

  it("keeps the stored original alias when only subtitles change", () => {
    const previous = createLibraryPlaybackEditorState(libraryAudio("x-silo-original"));
    expect(buildLibraryPlaybackMutations({ ...previous, subtitleMode: "off" }, previous)).toEqual([
      { key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, value: "off" },
    ]);
  });

  it("keeps a suggested regional tag without repeating the original choice", () => {
    const options = namedLanguageOptionsFor(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, null, [
      "x-silo-original",
      "pt-BR",
    ]).map((option) => option.value);
    expect(options).toContain("pt-BR");
    expect(options).not.toContain("x-silo-original");
  });

  it("names a profile default of x-silo-original as the unset row", () => {
    expect(getProfileDefaultLanguageHint("x-silo-original")).toBe(
      getProfileDefaultLanguageHint(null),
    );
    expect(getProfileDefaultLanguageHint(null)).toContain(originalLanguage());
  });
});
