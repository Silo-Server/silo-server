import { expect, it } from "vitest";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { withSavedSettingRow, type AdminSettingValueRow } from "./mirroredSettings";

// The next edit starts from the cached rows, so a save for one library or app
// family must not replace another's value.
it.each([
  ["library", { library_id: 1 }, { library_id: 2 }],
  ["app family", { client_family: "tv" }, { client_family: "web" }],
])("replaces only the row stored for the same %s", (_place, one, two) => {
  const row = (place: object, value: string) =>
    ({
      key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
      scope: "any",
      profile_id: "p1",
      revision: 1,
      value,
      ...place,
    }) as unknown as AdminSettingValueRow;
  expect(withSavedSettingRow([row(one, "off"), row(two, "auto")], row(two, "always"))).toEqual([
    row(one, "off"),
    row(two, "always"),
  ]);
});
