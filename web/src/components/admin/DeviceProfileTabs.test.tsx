import { render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { AdminUserSettingEntry } from "@/hooks/queries/admin/users";
import { SETTING_KEYS, SETTINGS_REVISION } from "@/lib/settingsContract";
import { DeviceProfileTabs } from "./deviceOverrides";

const MODE = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
const LANGUAGE = SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE;
const device = { userId: 1, deviceId: "d1", deviceName: "Laptop", devicePlatform: "Web" };

function row(key: string, value: string) {
  return {
    user_id: 1,
    profile_id: "p1",
    profile_name: "Main",
    device_id: "d1",
    device_name: "Laptop",
    device_platform: "Web",
    key,
    value,
    updated_at: "",
  };
}

// jsdom has none, and the sliders among the rows need it.
beforeEach(() =>
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  ),
);
afterEach(() => vi.unstubAllGlobals());

// The device's own behavior outranks the profile's, which decides otherwise.
it.each([
  { name: "inherits Off", deviceMode: undefined, isUsable: false },
  { name: "is Auto under a profile that is Off", deviceMode: "auto", isUsable: true },
])("offers a device's subtitle languages where it $name", ({ deviceMode, isUsable }) => {
  const stored = [MODE, LANGUAGE].map((key): AdminUserSettingEntry => {
    return { key, scope: "profile", profile_id: "p1", value: key === MODE ? "off" : "nl" };
  });
  const settings = [row(LANGUAGE, "de"), ...(deviceMode ? [row(MODE, deviceMode)] : [])];
  render(
    <DeviceProfileTabs
      profiles={[{ profileId: "p1", profileName: "Main", settings }]}
      showAllSettings
      manifestRevision={SETTINGS_REVISION}
      storedSettings={stored}
      device={device}
      onResetProfile={vi.fn()}
      onEditJson={vi.fn()}
      onResetSetting={vi.fn()}
      onChangeSetting={vi.fn()}
      onChooseAlwaysOn={() => Promise.resolve()}
      updatePending={false}
      isEditPending={() => false}
    />,
  );

  const controls = screen.getAllByRole("combobox");
  const at = controls.findIndex((control) => control.textContent === "German");
  const [behavior, language, fallback] = controls.slice(at - 1, at + 2);
  expect(behavior).toHaveTextContent(isUsable ? "Auto" : "Off");
  expect(behavior).toBeEnabled();
  for (const control of [language, fallback]) {
    if (isUsable) expect(control).toBeEnabled();
    else expect(control).toBeDisabled();
  }
});
