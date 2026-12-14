import { useCallback } from "react";
import {
  captureProfileRequestContext,
  getProfileTokenGeneration,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import {
  isSettingValueMissing,
  useClearSettingValue,
  useSetSettingValue,
  type EffectiveSettingsMap,
  type ProfileAuthorityFence,
  type SettingIdentity,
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

export const PROFILE_SCOPE: SettingIdentity = { scope: "profile" };
export const DEVICE_SCOPE: SettingIdentity = { scope: "profile_device" };

/** Whether the contract lets this key be overridden per device. */
export function isDeviceOverridable(key: SettingKey): boolean {
  return SETTING_DEFINITIONS[key].scopes.includes("profile_device");
}

/**
 * Whether a captured profile authority still matches the active account,
 * profile, and PIN token generation.
 */
export function isCapturedProfileAuthorityCurrent(
  profile: ProfileRequestContextSnapshot | null,
): boolean {
  return (
    profile !== null &&
    isCapturedProfileAuthorityActive(profile) &&
    (profile.profileTokenGeneration === undefined ||
      profile.profileTokenGeneration === getProfileTokenGeneration())
  );
}

/**
 * Captures the active profile authority both as an in-memory guard closure and
 * as a non-secret fence for TanStack mutation dispatch. The closure runs before
 * each step and after failures; the fence lets `mutationFn` re-verify the
 * active profile right before `v2(...)` after TanStack's `await onMutate` gap
 * without retaining access or PIN tokens in the mutation cache.
 */
export function captureProfileAuthority(assertActive?: () => void): {
  checkActive: () => void;
  profileAuthority: ProfileAuthorityFence | undefined;
} {
  const profile = captureProfileRequestContext();
  const profileAuthority: ProfileAuthorityFence | undefined = profile
    ? {
        authContextVersion: profile.authContextVersion,
        serverOrigin: profile.serverOrigin,
        profileId: profile.profileId,
        profileTokenGeneration: profile.profileTokenGeneration ?? getProfileTokenGeneration(),
      }
    : undefined;
  const checkActive = () => {
    assertActive?.();
    if (!isCapturedProfileAuthorityCurrent(profile)) {
      throw new StaleApiRequestContextError();
    }
  };
  return { checkActive, profileAuthority };
}

/**
 * Captures the active profile authority so a multi-step write stops before its
 * follow-up request if the viewer switches profiles, signs out, or loses PIN
 * verification while the first request is in flight. Composes with an optional
 * caller check captured earlier (for example, before entering a queue).
 */
export function captureProfileAuthorityGuard(assertActive?: () => void): () => void {
  return captureProfileAuthority(assertActive).checkActive;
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
      const { checkActive, profileAuthority } = captureProfileAuthority(assertActive);
      // The profile value is the durable expression, so it is written first: a
      // failed clear leaves the choice stored rather than losing it.
      checkActive();
      try {
        await setValue.mutateAsync({ key, value, identity: PROFILE_SCOPE, profileAuthority });
      } catch (error) {
        checkActive();
        throw error;
      }

      if (!isDeviceOverridable(key)) return;
      if (effective?.[key]?.source !== "profile_device") return;
      checkActive();
      try {
        await clearValue.mutateAsync({ key, identity: DEVICE_SCOPE, profileAuthority });
      } catch (error) {
        // Nothing to clear is the state this asks for.
        if (isSettingValueMissing(error)) return;
        checkActive();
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
      const { checkActive, profileAuthority } = captureProfileAuthority(assertActive);
      const clearScope = async (identity: SettingIdentity) => {
        checkActive();
        try {
          await clearValue.mutateAsync({ key, identity, profileAuthority });
        } catch (error) {
          if (isSettingValueMissing(error)) return;
          checkActive();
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
