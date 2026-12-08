import { useCallback } from "react";
import {
  isSettingValueMissing,
  useClearSettingValue,
  useSetSettingValue,
  type EffectiveSettingsMap,
  type SettingIdentity,
  type SettingSource,
} from "@/hooks/queries/settingValues";
import { SETTING_DEFINITIONS, type SettingKey } from "@/lib/settingsContract";

/**
 * Writing a profile default when a device override may be shadowing it.
 *
 * Every "Defaults" screen reads the *resolved* value and writes the profile
 * row. The contract resolves profile_device above profile, so if a device row
 * exists — the settings migration converts legacy user_device_settings rows
 * into profile_device ones, and other clients write them directly — the
 * profile write lands but the displayed value never moves: the override keeps
 * winning and the control snaps back. Clearing this device's row alongside the
 * profile write is what makes the control mean what it says, and is the only
 * affordance the web has for removing a migrated override.
 *
 * useAutoPlayNextSetting arrived at this shape first, for the same reason;
 * this is that logic with the key as a parameter.
 */

export class ProfileDefaultOverrideClearError extends Error {
  constructor(cause: unknown) {
    super("Couldn't clear this device's override", { cause });
  }
}

const PROFILE_SCOPE: SettingIdentity = { scope: "profile" };
const DEVICE_SCOPE: SettingIdentity = { scope: "profile_device" };

/** Whether the contract lets this key be overridden per device. */
export function isDeviceOverridable(key: SettingKey): boolean {
  return SETTING_DEFINITIONS[key].scopes.includes("profile_device");
}

/**
 * Returns a writer that saves at profile scope and clears any override on this
 * device. Pass the effective map the screen already reads so the clear is
 * skipped when the resolved value did not come from a device row — the common
 * case, and a DELETE for a row that does not exist is a wasted round trip.
 * An editor that resolves the current source when saving can pass it to save.
 */
export function useProfileDefaultWriter(effective: EffectiveSettingsMap | undefined) {
  const setValue = useSetSettingValue();
  const clearValue = useClearSettingValue();

  const save = useCallback(
    async (
      key: SettingKey,
      value: unknown,
      source: SettingSource | undefined = effective?.[key]?.source,
      assertActive?: () => void,
    ) => {
      // The profile value is the durable expression, so it is written first: a
      // failed clear leaves the choice stored rather than losing it.
      assertActive?.();
      await setValue.mutateAsync({ key, value, identity: PROFILE_SCOPE });

      if (!isDeviceOverridable(key)) return;
      if (source !== "profile_device") return;
      assertActive?.();
      try {
        await clearValue.mutateAsync({ key, identity: DEVICE_SCOPE });
      } catch (error) {
        // Nothing to clear is the state this asks for.
        if (isSettingValueMissing(error)) return;
        // The profile value is already stored, so callers must not read this
        // as a change that wasn't saved; the settings re-read decides.
        throw new ProfileDefaultOverrideClearError(error);
      }
    },
    [clearValue, effective, setValue],
  );

  /** Clear the profile row, and any device row shadowing it, so the key inherits again. */
  const reset = useCallback(
    async (key: SettingKey, assertActive?: () => void) => {
      const clearScope = async (identity: SettingIdentity) => {
        assertActive?.();
        try {
          await clearValue.mutateAsync({ key, identity });
        } catch (error) {
          if (isSettingValueMissing(error)) return;
          throw error;
        }
      };
      await clearScope(PROFILE_SCOPE);
      if (isDeviceOverridable(key)) await clearScope(DEVICE_SCOPE);
    },
    [clearValue],
  );

  return {
    save,
    reset,
    isSaving: setValue.isPending || clearValue.isPending,
  };
}
