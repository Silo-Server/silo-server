import { expect, it } from "vitest";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { withSavedSettingRow, type AdminSettingValueRow } from "./mirroredSettings";

// The next edit starts from the cached rows, so one library's save must not
// replace another library's value.
it("replaces only the row stored for the same library", () => {
  const row = (library_id: number, value: string) =>
    ({
      key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
      scope: "profile_library",
      profile_id: "p1",
      library_id,
      revision: 1,
      value,
    }) as unknown as AdminSettingValueRow;
  expect(withSavedSettingRow([row(1, "off"), row(2, "auto")], row(2, "always"))).toEqual([
    row(1, "off"),
    row(2, "always"),
  ]);
});
