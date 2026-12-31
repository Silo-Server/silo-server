import { useCallback } from "react";
import {
  isSettingValueMissing,
  useClearSettingValue,
  useSetSettingValue,
  useSetSettingValues,
  useStoredSettingValues,
  type EffectiveSettingsMap,
  type SettingIdentity,
} from "@/hooks/queries/settingValues";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";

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

export const PROFILE_SCOPE: SettingIdentity = { scope: "profile" };
export const DEVICE_SCOPE: SettingIdentity = { scope: "profile_device" };

/** Whether the contract lets this key be overridden per device. */
export function isDeviceOverridable(key: SettingKey): boolean {
  return SETTING_DEFINITIONS[key].scopes.includes("profile_device");
}

/**
 * Returns a writer that saves at profile scope and clears any override on this
 * device. Pass the effective map the screen already reads so the clear is
 * skipped when the resolved value did not come from a device row — the common
 * case, and a DELETE for a row that does not exist is a wasted round trip.
 */
export function useProfileDefaultWriter(effective: EffectiveSettingsMap | undefined) {
  const setValue = useSetSettingValue();
  const clearValue = useClearSettingValue();

  const save = useCallback(
    async (key: SettingKey, value: unknown, assertActive?: () => void) => {
      // The profile value is the durable expression, so it is written first: a
      // failed clear leaves the choice stored rather than losing it.
      assertActive?.();
      await setValue.mutateAsync({ key, value, identity: PROFILE_SCOPE });

      if (!isDeviceOverridable(key)) return;
      if (effective?.[key]?.source !== "profile_device") return;
      assertActive?.();
      try {
        await clearValue.mutateAsync({ key, identity: DEVICE_SCOPE });
      } catch (error) {
        // Nothing to clear is the state this asks for.
        if (isSettingValueMissing(error)) return;
        // The profile value is already stored, so callers must not read this
        // as a change that wasn't saved; the settings re-read decides.
        throw new Error("Couldn't clear this device's override", { cause: error });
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

const SUBTITLE_LANGUAGE_KEYS = [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE] as const;

/**
 * The subtitle language behind a save that reaches the profile's other devices,
 * given values resolved on this one. A language set only on this device doesn't
 * answer for them, so the profile's own is read instead. Pass no values after a
 * failed read: an older language may have been cleared since.
 */
export function useSubtitleLanguageBeyondDevice(effective: EffectiveSettingsMap | undefined) {
  const applied = effective?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE];
  const onlyHere = applied?.source === "profile_device" && Boolean(applied.value);
  const profile = useStoredSettingValues({
    keys: SUBTITLE_LANGUAGE_KEYS,
    identity: PROFILE_SCOPE,
    enabled: onlyHere,
  });
  return {
    /** Null when no language applies there, or it couldn't be read. */
    language:
      (onlyHere
        ? !profile.isError && profile.data?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]
        : applied?.value) || null,
    isLoading: profile.isLoading,
  };
}

/**
 * Like useProfileDefaultWriter's save, for defaults that only make sense
 * together: one write stores them all and clears this device's overrides of
 * them, or changes nothing.
 */
export function useProfileDefaultsWriter(effective: EffectiveSettingsMap | undefined) {
  const { mutateAsync, isPending } = useSetSettingValues();
  const save = useCallback(
    (values: Partial<Record<SettingKey, unknown>>) =>
      mutateAsync(
        (Object.keys(values) as SettingKey[]).flatMap((key) => [
          { key, value: values[key], identity: PROFILE_SCOPE },
          ...(effective?.[key]?.source === "profile_device"
            ? [{ key, clear: true as const, identity: DEVICE_SCOPE }]
            : []),
        ]),
      ),
    [effective, mutateAsync],
  );
  return { save, isSaving: isPending };
}
