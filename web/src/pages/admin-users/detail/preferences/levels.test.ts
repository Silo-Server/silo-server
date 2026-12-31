import { expect, it } from "vitest";

import type { AdminUserSettingEntry } from "@/hooks/queries/admin/users";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { addableSettings, isUnusedSubtitleSetting, type PreferenceLevel } from "./levels";

const FALLBACK = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;

function entry(scope: AdminUserSettingEntry["scope"], value: string): AdminUserSettingEntry {
  return { key: SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, scope, profile_id: "p1", value };
}

const device = {
  id: "device.p1.d1",
  kind: "device",
  identity: { scope: "profile_device", profileId: "p1", deviceId: "d1" },
} as const;
const series = {
  id: "series.p1.s1",
  kind: "series",
  identity: { scope: "profile_series", profileId: "p1", seriesId: "s1" },
} as const;

it.each([
  { name: "no language", at: device, profile: [], other: [], isUnused: true },
  {
    name: "the profile's language",
    at: device,
    profile: [entry("profile", "nl")],
    other: [],
    isUnused: false,
  },
  {
    name: "None on the device",
    at: device,
    profile: [entry("profile", "nl")],
    here: [entry("profile_device", "")],
    other: [],
    isUnused: true,
  },
  {
    name: "a series whose library may set one",
    at: series,
    profile: [],
    other: [entry("profile_library", "nl")],
    isUnused: false,
  },
  {
    name: "a series whose library is set to None",
    at: series,
    profile: [],
    other: [entry("profile_library", "")],
    isUnused: true,
  },
])("knows whether a level has a language to fall back from: $name", (tc) => {
  const here = tc.here ?? [];
  const level: PreferenceLevel = {
    ...tc.at,
    profileId: "p1",
    profileName: "Main",
    name: "Level",
    entries: here,
  };
  const all = [...tc.profile, ...here, ...tc.other];
  expect(isUnusedSubtitleSetting(FALLBACK, level, tc.profile, all)).toBe(tc.isUnused);
});

function mode(scope: AdminUserSettingEntry["scope"], value: string): AdminUserSettingEntry {
  return { ...entry(scope, value), key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE };
}

it.each([
  { name: "the profile is Off", at: device, here: [], other: [], isUnused: true },
  {
    name: "the device is Auto",
    at: device,
    here: [mode("profile_device", "auto")],
    other: [],
    isUnused: false,
  },
  {
    name: "a series whose library may be Auto",
    at: series,
    here: [],
    other: [mode("profile_library", "auto")],
    isUnused: false,
  },
  {
    name: "a device beside a library that is Auto",
    at: device,
    here: [],
    other: [mode("profile_library", "auto")],
    isUnused: true,
  },
])("counts the languages as unused only where subtitles are Off: $name", (tc) => {
  const profile = [entry("profile", "nl"), mode("profile", "off")];
  const level: PreferenceLevel = {
    ...tc.at,
    profileId: "p1",
    profileName: "Main",
    name: "Level",
    entries: tc.here,
  };
  const settings = addableSettings(level, profile, [...profile, ...tc.here, ...tc.other])
    .flatMap((group) => group.settings)
    .filter(({ key }) => /subtitle_(mode|(fallback_)?language)$|forced_subtitles$/.test(key));
  expect(settings.map(({ key, unused }) => [key, unused])).toEqual([
    [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, false],
    [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, tc.isUnused],
    [FALLBACK, tc.isUnused],
    [SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES, false],
  ]);
});
