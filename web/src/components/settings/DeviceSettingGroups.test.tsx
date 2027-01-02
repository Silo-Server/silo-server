import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import type { EffectiveSetting } from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { DeviceSettingGroups } from "./DeviceSettingGroups";

const MODE = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
const LANGUAGE = SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE;
const FALLBACK = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;
const FORCED = SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES;

function setting(key: string, value: unknown, scope: string) {
  return { key, value, source: scope, scope, definition_revision: 1 } as EffectiveSetting;
}

// A language stored on the device must stay removable while nothing uses it.
it.each([
  { mode: "off", isUsable: false },
  { mode: "auto", isUsable: true },
  { mode: undefined, isUsable: true },
])("offers a device's subtitle languages by its behavior: $mode", ({ mode, isUsable }) => {
  render(
    <DeviceSettingGroups
      keys={[FORCED, FALLBACK, LANGUAGE, MODE]}
      settings={{
        ...(mode ? { [MODE]: setting(MODE, mode, "profile") } : {}),
        [LANGUAGE]: setting(LANGUAGE, "nl", "profile_device"),
        [FALLBACK]: setting(FALLBACK, "en", "profile"),
        [FORCED]: setting(FORCED, true, "profile"),
      }}
      owner={{ self: true, name: "" }}
      onChange={vi.fn()}
      onChooseAlwaysOn={() => Promise.resolve()}
      onReset={vi.fn()}
    />,
  );

  const [behavior, language, fallback] = screen.getAllByRole("combobox");
  expect(behavior).toHaveAccessibleName("Subtitles");
  expect(behavior).toBeEnabled();
  expect(language).toHaveTextContent("Dutch");
  expect(fallback).toHaveTextContent("English");
  for (const control of [language, fallback]) {
    if (isUsable) expect(control).toBeEnabled();
    else expect(control).toBeDisabled();
  }
  expect(screen.getByRole("switch")).toBeEnabled();
  expect(screen.getByRole("button", { name: /Use your/ })).toBeEnabled();
});
