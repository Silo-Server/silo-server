import { expect, it } from "vitest";

import type { AdminUserSettingEntry } from "@/hooks/queries/admin/users";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { levelLacksSubtitleLanguage, type PreferenceLevel } from "./levels";

const language = (scope: AdminUserSettingEntry["scope"], value: string): AdminUserSettingEntry => ({
  key: SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
  scope,
  profile_id: "p1",
  value,
});
const mode = (scope: AdminUserSettingEntry["scope"], value: string): AdminUserSettingEntry => ({
  ...language(scope, value),
  key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
});

// On a library, a device's own value can apply instead of the profile's.
it.each([
  { name: "nothing set", expected: true },
  { name: "a profile set to Off", profile: [mode("profile", "off")], expected: false },
  {
    name: "Auto here over a profile set to Off",
    profile: [mode("profile", "off")],
    here: [mode("profile_library", "auto")],
    expected: true,
  },
  {
    name: "Off here over a profile set to Always on",
    profile: [mode("profile", "always")],
    here: [mode("profile_library", "off")],
    expected: false,
  },
  { name: "a device set to Off", devices: [mode("profile_device", "off")], expected: false },
  {
    name: "a device with a language",
    devices: [language("profile_device", "nl")],
    expected: false,
  },
  { name: "a device set to None", devices: [language("profile_device", "")], expected: true },
  {
    name: "a device set to Off under Auto here",
    here: [mode("profile_library", "auto")],
    devices: [mode("profile_device", "off")],
    expected: true,
  },
])(
  "says a library lacks a subtitle language only when that is known: $name",
  ({ profile = [], here = [], devices = [], expected }) => {
    const level: PreferenceLevel = {
      id: "library.p1.1",
      kind: "library",
      identity: { scope: "profile_library", profileId: "p1", libraryId: 1 },
      profileId: "p1",
      profileName: "Main",
      name: "Movies",
      entries: here,
    };
    expect(levelLacksSubtitleLanguage(level, profile, [...profile, ...here, ...devices])).toBe(
      expected,
    );
  },
);
