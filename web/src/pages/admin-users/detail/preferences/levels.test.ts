import { expect, it } from "vitest";

import type { AdminUserSettingEntry } from "@/hooks/queries/admin/users";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { isUnusedFallback, type PreferenceLevel } from "./levels";

const FALLBACK = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;

function entry(scope: AdminUserSettingEntry["scope"], value: string): AdminUserSettingEntry {
  return { key: SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, scope, profile_id: "p1", value };
}

it.each([
  { name: "no language", profile: [], here: [], isUnused: true },
  { name: "the profile's language", profile: [entry("profile", "nl")], here: [], isUnused: false },
  {
    name: "None on the device",
    profile: [entry("profile", "nl")],
    here: [entry("profile_device", "")],
    isUnused: true,
  },
])("knows when a device has no language to fall back from: $name", (tc) => {
  const level: PreferenceLevel = {
    id: "device.p1.d1",
    kind: "device",
    identity: { scope: "profile_device", profileId: "p1", deviceId: "d1" },
    profileId: "p1",
    profileName: "Main",
    name: "TV",
    entries: tc.here,
  };
  const all = [...tc.profile, ...tc.here];
  expect(isUnusedFallback(FALLBACK, level, tc.profile, all)).toBe(tc.isUnused);
});
