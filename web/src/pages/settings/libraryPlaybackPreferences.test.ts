import { describe, expect, it } from "vitest";
import { SETTING_KEYS } from "@/lib/settingsContract";

import {
  INHERIT_VALUE,
  NONE_VALUE,
  buildLibraryPlaybackMutations,
  createLibraryPlaybackEditorState,
} from "./libraryPlaybackPreferences";

describe("library audio language: Original language", () => {
  it("stores the Original language choice as null, and inherit as no row", () => {
    const base = createLibraryPlaybackEditorState(undefined);
    expect(base.audioLanguage).toBe(INHERIT_VALUE);
    const choice = { ...base, audioLanguage: NONE_VALUE };
    const [original] = buildLibraryPlaybackMutations(choice, base);
    expect(original).toEqual({ key: SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, value: null });
    const [inherit] = buildLibraryPlaybackMutations(base, choice);
    expect(inherit).toEqual({ key: SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE });
  });
});
