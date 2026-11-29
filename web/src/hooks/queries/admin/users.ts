import {
  listAdminSettingValues,
  setAdminSettingValue,
  deleteAdminSettingValue,
  captureAdminSettingAuthority,
} from "@/api/v2/adminAccountSettings";
import { requireAdminAuthority } from "@/api/v2/adminAuthority";
import {
  listAdminDevices,
  getAdminDevice,
  resetAdminDeviceLearnedLimit,
} from "@/api/v2/adminDevices";
import { readableErrorText, V2ProblemError } from "@/api/v2/request";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import { captureProfileRequestContext } from "@/api/client";
import type { AdminUser, CreateUserRequest, UpdateUserRequest } from "@/api/types";
import {
  adminUserScope,
  captureAdminUserAuthority,
  listAdminUsers,
  getAdminUserSnapshot,
  isStrongTag,
  createAdminUser,
  updateAdminUser,
  deleteAdminUser,
  impersonateAdminUser,
  issueAdminPasswordReset,
  transferAdminUserOwnership,
  getAdminUserCapabilities,
  getAdminUserPolicyDefaults,
  type AdminUserEditor,
} from "@/api/v2/adminUsers";
export { adminUserFromV2 } from "@/api/v2/adminUsers";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { adminKeys } from "../keys";
import { settingWriteOptions, toastSettingWriteError } from "../settingWriteOffline";
import { useAdminUserProfiles } from "./history";
import {
  MIRRORED_SETTING_KEYS,
  withSavedSettingRow,
  type AdminSettingValueRow,
} from "./mirroredSettings";
import { toast } from "sonner";
import { t } from "@/i18n";

const ADMIN_STALE_TIME = 30_000;

// ─────────────────────────────────────────────────────────────────────
// Canonical admin settings surface.
//
// The string-registry routes (/admin/users/{id}/settings*,
// /device-settings*) were removed server-side in the settings-contract
// cutover; the replacement is the canonical values API:
//   GET    /admin/users/{id}/settings/values
//   PUT    /admin/users/{id}/settings/values/{key}?scope=…
//   DELETE /admin/users/{id}/settings/values/{key}?scope=…
// Values there are typed JSON at an explicit scope. The admin controls still
// edit strings (the registry-era shape the components speak), so these hooks
// are the seam: display stringifies, save re-types through the generated
// contract so requests carry what the server's validation expects.
// ─────────────────────────────────────────────────────────────────────

/** The scopes the canonical settings API stores values at. */
export type AdminSettingScope =
  | "account"
  | "profile"
  | "profile_client"
  | "profile_device"
  | "profile_library"
  | "profile_series";

export type AdminSettingClientFamily = "tv" | "mobile" | "tablet" | "desktop" | "web";

/** Locates the exact row a mutation addresses. */
export interface AdminSettingIdentity {
  scope: AdminSettingScope;
  profileId?: string;
  clientFamily?: AdminSettingClientFamily;
  deviceId?: string;
  libraryId?: number;
  seriesId?: string;
}

/** One stored setting row at any scope, string-valued for the admin controls. */
export interface AdminUserSettingEntry {
  key: string;
  scope: AdminSettingScope;
  profile_id?: string;
  client_family?: AdminSettingClientFamily;
  device_id?: string;
  library_id?: number;
  series_id?: string;
  value: string;
  updated_at?: string;
}

export interface AdminDeviceSetting {
  user_id: number;
  profile_id: string;
  profile_name?: string;
  device_id: string;
  device_name: string;
  device_platform: string;
  key: string;
  value: string;
  updated_at: string;
}

/** Renders a typed JSON value in the string form the admin controls edit. */
export function settingValueToString(value: unknown): string {
  if (value === null || value === undefined) return "";
  if (typeof value === "string") return value;
  if (typeof value === "boolean" || typeof value === "number") return String(value);
  return JSON.stringify(value);
}

/**
 * Re-types an edited string through the generated contract. Throwing (inside
 * a mutationFn) surfaces as the mutation's error toast, which beats sending a
 * value the server will refuse anyway.
 */
export function settingValueFromString(key: string, raw: string): unknown {
  const definition = SETTING_DEFINITIONS[key as SettingKey];
  const trimmed = raw.trim();
  if (definition?.nullable && trimmed === "") return null;
  switch (definition?.type) {
    case "boolean":
      return trimmed === "true";
    case "integer":
    case "number": {
      const parsed = Number(trimmed);
      if (!Number.isFinite(parsed)) {
        throw new Error(t("web.common.settingValue.notANumber", { key, raw }));
      }
      return definition.type === "integer" ? Math.trunc(parsed) : parsed;
    }
    case "object":
      try {
        return JSON.parse(trimmed) as unknown;
      } catch {
        throw new Error(t("web.common.settingValue.invalidJson", { key }));
      }
    default:
      // Strings, enums and language tags travel as themselves; so does a key
      // this build's contract does not know — the server answers with its own
      // authoritative error.
      return raw;
  }
}

const adminUserSettingValuesKey = (
  authority: Parameters<typeof adminUserScope>[0],
  userId: number,
) => [...adminUsersKey(adminUserScope(authority)), "settings", userId];

/** Every explicit canonical value the target user has stored, all scopes. */
function useAdminUserSettingValues(userId: number) {
  const authority = captureProfileRequestContext();
  return useQuery({
    queryKey: adminUserSettingValuesKey(authority, userId),
    queryFn: async () => {
      const response = await listAdminSettingValues(
        userId,
        authority ?? captureAdminSettingAuthority(),
      );
      return response.values;
    },
    enabled: authority !== null,
    retry: false,
    staleTime: ADMIN_STALE_TIME,
  });
}

function invalidateAdminDeviceCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  userId: number,
  authority: ReturnType<typeof captureAdminSettingAuthority>,
) {
  // Device overrides derive from the canonical values list, which lives under
  // the userSettings key.
  queryClient.invalidateQueries({ queryKey: adminUserSettingValuesKey(authority, userId) });
  // Admin › Devices (and each device's detail, under the same prefix) and the
  // account's device card count overrides per device.
  queryClient.invalidateQueries({ queryKey: adminKeys.devices() });
  queryClient.invalidateQueries({
    queryKey: [...adminUsersKey(adminUserScope(authority)), ACCOUNT_DEVICES_QUERY, userId],
  });
}

/** A Preferences write to a device-level value changes the device counts too. */
function invalidateAfterPreferenceWrite(
  queryClient: ReturnType<typeof useQueryClient>,
  authority: ReturnType<typeof captureAdminSettingAuthority>,
  userId: number,
  identity: AdminSettingIdentity,
) {
  if (identity.scope === "profile_device") {
    invalidateAdminDeviceCaches(queryClient, userId, authority);
  } else {
    queryClient.invalidateQueries({ queryKey: adminUserSettingValuesKey(authority, userId) });
  }
}

/** A removal's keys with the mirrored half of each pair it also clears. */
function withMirroredKeys(removedKeys: readonly string[]) {
  return new Set(
    removedKeys.flatMap((key) => {
      const mirror = MIRRORED_SETTING_KEYS[key];
      return mirror ? [key, mirror] : [key];
    }),
  );
}

/** Whether a cached row is stored at the identity under one of the keys. */
function isRowAt(row: AdminSettingValueRow, identity: AdminSettingIdentity, keys: Set<string>) {
  // useAdminUserDeviceSettings reports a missing id as "".
  const same = (a: string | number | null | undefined, b: string | number | undefined) =>
    String(a ?? "") === String(b ?? "");
  return (
    row.scope === identity.scope &&
    same(row.profile_id, identity.profileId) &&
    same(row.client_family, identity.clientFamily) &&
    same(row.device_id, identity.deviceId) &&
    same(row.library_id, identity.libraryId) &&
    same(row.series_id, identity.seriesId) &&
    keys.has(row.key)
  );
}

/**
 * One write of a row: its revision and write time. A row deleted and saved
 * again gets a new write time even if its revision starts over.
 */
const rowVersion = (row: AdminSettingValueRow) => `${row.revision}@${row.updated_at ?? ""}`;

/** The cached version of each row a removal targets, by key. */
type RemovedRowVersions = ReadonlyMap<string, string>;

/**
 * Reads the cached version of each row a removal targets, before it is sent.
 * Once it settles, only rows still at that version are the ones it cleared;
 * a row saved meanwhile is newer and stays.
 */
function cachedRowVersions(
  queryClient: ReturnType<typeof useQueryClient>,
  authority: ReturnType<typeof captureAdminSettingAuthority>,
  userId: number,
  identity: AdminSettingIdentity,
  removedKeys: readonly string[],
): RemovedRowVersions {
  const keys = withMirroredKeys(removedKeys);
  const rows =
    queryClient.getQueryData<AdminSettingValueRow[]>(
      adminUserSettingValuesKey(authority, userId),
    ) ?? [];
  return new Map(
    rows.filter((row) => isRowAt(row, identity, keys)).map((row) => [row.key, rowVersion(row)]),
  );
}

/**
 * Takes removed setting rows out of the cached settings list before the
 * removal settles. The Preferences tab and a reopened subtitle appearance
 * editor read their rows and override flags from that list, so they can't
 * wait on a refetch that may be slow, skipped or fail: they would offer the
 * deleted values back. With `versions`, only rows the removal cleared go:
 * a row saved after it was sent stays.
 */
async function dropAdminSettingRows(
  queryClient: ReturnType<typeof useQueryClient>,
  authority: ReturnType<typeof captureAdminSettingAuthority>,
  userId: number,
  identity: AdminSettingIdentity,
  removedKeys: readonly string[],
  versions?: RemovedRowVersions,
) {
  if (removedKeys.length === 0) return;
  const keys = withMirroredKeys(removedKeys);
  const settingsKey = adminUserSettingValuesKey(authority, userId);
  await queryClient.cancelQueries({ queryKey: settingsKey });
  queryClient.setQueryData<AdminSettingValueRow[]>(settingsKey, (rows) =>
    rows?.filter(
      (row) =>
        !(
          isRowAt(row, identity, keys) &&
          (versions === undefined || versions.get(row.key) === rowVersion(row))
        ),
    ),
  );
}

const deviceOverride = (target: { profileId: string; deviceId: string }): AdminSettingIdentity => ({
  scope: "profile_device",
  profileId: target.profileId,
  deviceId: target.deviceId,
});

/**
 * Takes reset device overrides out of the cached settings list: the rows at
 * the versions read before the reset was sent (cachedRowVersions).
 */
function dropAdminDeviceOverrideRows(
  queryClient: ReturnType<typeof useQueryClient>,
  authority: ReturnType<typeof captureAdminSettingAuthority>,
  target: {
    userId: number;
    profileId: string;
    deviceId: string;
    keys: readonly string[];
    versions: RemovedRowVersions;
  },
) {
  return dropAdminSettingRows(
    queryClient,
    authority,
    target.userId,
    deviceOverride(target),
    target.keys,
    target.versions,
  );
}

export const adminUsersKey = (scope = adminUserScope()) => [...adminKeys.users(), scope];
/** The name of the account devices query (useAdminUserDevices) under adminUsersKey. */
export const ACCOUNT_DEVICES_QUERY = "account-devices";
export async function fetchAllAdminUsers(signal?: AbortSignal): Promise<AdminUser[]> {
  return listAdminUsers(captureAdminUserAuthority(), signal);
}
export function useAdminUsers() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: adminUsersKey(adminUserScope(context)),
    queryFn: ({ signal }) => listAdminUsers(context ?? captureAdminUserAuthority(), signal),
    enabled: context !== null,
    retry: false,
    staleTime: ADMIN_STALE_TIME,
  });
}
/** Whether the signed-in account is the server Owner, read from the account list. */
export function useViewerIsOwner(viewerId: number | undefined): boolean {
  const { data } = useAdminUsers();
  return data?.some((u) => u.id === viewerId && u.is_owner) ?? false;
}
export function useAdminUser(id: number) {
  const context = captureProfileRequestContext();
  const query = useQuery({
    queryKey: [...adminUsersKey(adminUserScope(context)), "detail", id],
    queryFn: () => getAdminUserSnapshot(id, context ?? captureAdminUserAuthority()),
    enabled: context !== null && Number.isSafeInteger(id) && id > 0,
    retry: false,
    staleTime: ADMIN_STALE_TIME,
  });
  // A proxy that strips the ETag leaves the account readable but not editable.
  const editor = query.data && isStrongTag(query.data.etag) ? query.data : undefined;
  return { ...query, editor, data: query.data?.user };
}
export function useAdminUserCapabilities() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminUsersKey(adminUserScope(context)), "capabilities"],
    queryFn: () => getAdminUserCapabilities(context ?? captureAdminUserAuthority()),
    enabled: context !== null,
    retry: false,
    staleTime: ADMIN_STALE_TIME,
  });
}
// The values change only with a server upgrade.
export function useAdminPolicyDefaults() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminKeys.policyDefaults(), adminUserScope(context)],
    queryFn: () => getAdminUserPolicyDefaults(context ?? captureAdminUserAuthority()),
    enabled: context !== null,
    retry: false,
    staleTime: Infinity,
  });
}
export function useCreateUser() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({
      body,
      profileContext,
    }: {
      body: CreateUserRequest;
      profileContext: ReturnType<typeof captureAdminUserAuthority>;
    }) => createAdminUser(body, profileContext),
    retry: false,
    gcTime: 0,
    onSuccess: (_data, { profileContext }) => {
      void client.invalidateQueries({ queryKey: adminUsersKey(adminUserScope(profileContext)) });
    },
  });
}
export function useUpdateUser() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ editor, body }: { editor: AdminUserEditor; body: UpdateUserRequest }) =>
      updateAdminUser(editor, body),
    retry: false,
    gcTime: 0,
    onSuccess: (_data, { editor }) => {
      const scope = adminUserScope(editor.profileContext);
      void client.invalidateQueries({ queryKey: adminUsersKey(scope) });
      void client.invalidateQueries({ queryKey: [...adminKeys.accessGroups(), scope] });
    },
  });
}
export function useDeleteUser() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: deleteAdminUser,
    retry: false,
    onSuccess: (_data, editor) => {
      const scope = adminUserScope(editor.profileContext);
      void client.invalidateQueries({ queryKey: adminUsersKey(scope) });
      void client.invalidateQueries({ queryKey: [...adminKeys.accessGroups(), scope] });
    },
  });
}

/**
 * How many settings the account stores, split into account/profile scopes and
 * per-device overrides. Reads only this account's values, unlike
 * useAdminUserDeviceSettings, which also loads every device to name them.
 */
export function useAdminUserSettingCounts(userId: number) {
  const values = useAdminUserSettingValues(userId);
  return useMemo(() => {
    const rows = values.data ?? [];
    const device = rows.filter((row) => row.scope === "profile_device").length;
    return {
      account: rows.length - device,
      device,
      isLoading: values.isLoading,
      isError: values.isError,
    };
  }, [values.data, values.isLoading, values.isError]);
}

/**
 * Every setting the target user stores, at every scope (device rows included),
 * from this account's own values alone: no device or fleet reads.
 */
export function useAdminUserSettings(userId: number) {
  const values = useAdminUserSettingValues(userId);
  const data = useMemo<AdminUserSettingEntry[]>(
    () =>
      (values.data ?? []).map((row) => ({
        key: row.key,
        scope: row.scope,
        profile_id: row.profile_id,
        client_family: row.client_family,
        device_id: row.device_id,
        library_id: row.library_id,
        series_id: row.series_id,
        value: settingValueToString(row.value),
        updated_at: row.updated_at,
      })),
    [values.data],
  );
  return { data, isLoading: values.isLoading, isError: values.isError };
}

export function useUpdateAdminUserSetting() {
  const queryClient = useQueryClient();
  const authority = captureAdminSettingAuthority();
  return useMutation({
    ...settingWriteOptions,
    retry: false,
    mutationFn: async ({
      userId,
      key,
      identity,
      value,
    }: {
      userId: number;
      key: string;
      identity: AdminSettingIdentity;
      value: string;
    }) =>
      setAdminSettingValue(userId, key, identity, settingValueFromString(key, value), authority),
    onSuccess: (_data, variables) => {
      toast.success(t("web.admin.common.users.settingUpdated"));
      invalidateAfterPreferenceWrite(queryClient, authority, variables.userId, variables.identity);
    },
    onError: (err) => {
      toastSettingWriteError(err, t("web.admin.common.users.settingSaveFailed"));
    },
  });
}

export function useDeleteAdminUserSetting() {
  const queryClient = useQueryClient();
  const authority = captureAdminSettingAuthority();
  return useMutation({
    ...settingWriteOptions,
    retry: false,
    mutationFn: async ({
      userId,
      key,
      identity,
    }: {
      userId: number;
      key: string;
      identity: AdminSettingIdentity;
    }) => {
      if (key === SETTING_KEYS.NAV_SHORTCUTS) {
        // Shortcut history is revisioned and may not be erased. Its reset is
        // the atomic empty document accepted by the canonical admin endpoint.
        await setAdminSettingValue(userId, key, identity, { items: [] }, authority);
        return;
      }
      await deleteAdminSettingValue(userId, key, identity, authority);
    },
    onSuccess: async (_data, variables) => {
      toast.success(t("web.admin.common.users.settingReset"));
      // A shortcut reset stores an empty document rather than deleting the
      // row, so that row stays until the refetch brings the stored value.
      if (variables.key !== SETTING_KEYS.NAV_SHORTCUTS) {
        await dropAdminSettingRows(queryClient, authority, variables.userId, variables.identity, [
          variables.key,
        ]);
      }
      invalidateAfterPreferenceWrite(queryClient, authority, variables.userId, variables.identity);
    },
    onError: (err) => {
      toastSettingWriteError(err, t("web.admin.common.users.settingResetFailed"));
    },
  });
}

/**
 * The target user's device overrides, enriched with device and profile names
 * the way the removed /device-settings endpoint reported them: the canonical
 * rows carry only ids, so names come from the devices list and the profile
 * list and degrade to the raw id when a registration is gone.
 */
export function useAdminUserDeviceSettings(userId: number) {
  const values = useAdminUserSettingValues(userId);
  const devices = useAdminDevices();
  const profiles = useAdminUserProfiles(userId);

  const data = useMemo<AdminDeviceSetting[]>(() => {
    const deviceMeta = new Map<string, { name: string; platform: string }>();
    for (const device of devices.data ?? []) {
      if (device.user_id === userId) {
        deviceMeta.set(device.device_id, {
          name: device.device_name,
          platform: device.device_platform,
        });
      }
    }
    const profileNames = new Map(
      (profiles.data ?? []).map((profile) => [profile.id, profile.name]),
    );
    return (values.data ?? [])
      .filter((row) => row.scope === "profile_device")
      .map((row) => {
        const meta = row.device_id ? deviceMeta.get(row.device_id) : undefined;
        return {
          user_id: userId,
          profile_id: row.profile_id ?? "",
          profile_name: row.profile_id ? profileNames.get(row.profile_id) : undefined,
          device_id: row.device_id ?? "",
          device_name: meta?.name ?? "",
          device_platform: meta?.platform ?? "",
          key: row.key,
          value: settingValueToString(row.value),
          updated_at: row.updated_at ?? "",
        };
      });
  }, [values.data, devices.data, profiles.data, userId]);

  return { data, isLoading: values.isLoading, isError: values.isError };
}

/**
 * One device's overrides, canonically.
 *
 * The device detail compatibility array (including its v2 projection) still
 * reports rows straight out of the legacy user_device_settings table, which
 * the settings-contract migration folded into user_setting_values and which
 * nothing canonical writes to any more. Reading the values API instead means
 * the panel shows both storage generations — the migrated legacy rows and
 * everything written since — rather than a table that only ever shrinks.
 */
export function useAdminDeviceOverrides(userId: number, deviceId: string) {
  const settings = useAdminUserDeviceSettings(userId);
  const data = useMemo(
    () => settings.data.filter((setting) => setting.device_id === deviceId),
    [settings.data, deviceId],
  );
  return { data, isLoading: settings.isLoading, isError: settings.isError };
}

export function useUpdateAdminUserDeviceSetting() {
  const queryClient = useQueryClient();
  const authority = captureAdminSettingAuthority();
  return useMutation({
    ...settingWriteOptions,
    retry: false,
    mutationFn: async ({
      userId,
      profileId,
      deviceId,
      key,
      value,
    }: {
      userId: number;
      profileId: string;
      deviceId: string;
      key: string;
      value: string;
    }) =>
      setAdminSettingValue(
        userId,
        key,
        { scope: "profile_device", profileId, deviceId },
        settingValueFromString(key, value),
        authority,
      ),
    onSuccess: async (stored, variables) => {
      toast.success(t("web.admin.common.users.deviceOverrideUpdated"));
      // Put the stored row in the cached list before the save settles: the
      // subtitle appearance editor builds each save on that row, and a
      // reopened editor starts from it, so it can't wait on a refetch that may
      // be slow, skipped (the list isn't on screen) or fail.
      const settingsKey = adminUserSettingValuesKey(authority, variables.userId);
      await queryClient.cancelQueries({ queryKey: settingsKey });
      queryClient.setQueryData<AdminSettingValueRow[]>(settingsKey, (rows) =>
        rows ? withSavedSettingRow(rows, stored) : rows,
      );
      invalidateAdminDeviceCaches(queryClient, variables.userId, authority);
      queryClient.invalidateQueries({
        queryKey: adminKeys.deviceDetail(variables.userId, variables.deviceId),
      });
    },
    onError: (err) => {
      toastSettingWriteError(err, t("web.admin.common.users.deviceOverrideSaveFailed"));
    },
  });
}

export function useDeleteAdminUserDeviceSetting() {
  const queryClient = useQueryClient();
  const authority = captureAdminSettingAuthority();
  return useMutation({
    ...settingWriteOptions,
    retry: false,
    mutationFn: async ({
      userId,
      profileId,
      deviceId,
      key,
    }: {
      userId: number;
      profileId: string;
      deviceId: string;
      key: string;
    }) => {
      const identity = deviceOverride({ profileId, deviceId });
      // Read before the delete is sent: a save that settles before the
      // delete's answer arrives puts a newer row in the list, and that row stays.
      const versions = cachedRowVersions(queryClient, authority, userId, identity, [key]);
      try {
        await deleteAdminSettingValue(userId, key, identity, authority);
      } catch (err) {
        // 404: another admin or tab reset it first. That is the state this
        // reset asked for, so it succeeds and drops the row like any other.
        if (!(err instanceof V2ProblemError && err.status === 404)) throw err;
        // Like a 204, it counts only while the profile that sent it is active.
        requireAdminAuthority(authority);
      }
      return versions;
    },
    onSuccess: async (versions, variables) => {
      toast.success(t("web.admin.common.users.deviceOverrideReset"));
      await dropAdminDeviceOverrideRows(queryClient, authority, {
        ...variables,
        keys: [variables.key],
        versions,
      });
      invalidateAdminDeviceCaches(queryClient, variables.userId, authority);
      queryClient.invalidateQueries({
        queryKey: adminKeys.deviceDetail(variables.userId, variables.deviceId),
      });
    },
    onError: (err) => {
      toastSettingWriteError(err, t("web.admin.common.users.deviceOverrideResetFailed"));
    },
  });
}

/**
 * Resets every override for one (profile, device) pair. The bulk server route
 * went away with the registry API, so this issues one canonical delete per
 * key; a 404 means the row is already gone, which is the goal state, not a
 * failure.
 */
export function useDeleteAllAdminUserDeviceSettingsForDevice() {
  const queryClient = useQueryClient();
  const authority = captureAdminSettingAuthority();
  return useMutation({
    ...settingWriteOptions,
    retry: false,
    mutationFn: async ({
      userId,
      profileId,
      deviceId,
      keys,
    }: {
      userId: number;
      profileId: string;
      deviceId: string;
      keys: readonly string[];
    }) => {
      // One delete clears both halves of a mirrored pair, so send it once: a
      // second delete would erase a save made after the first one landed.
      const sent = new Set<string>();
      const deletes = keys.filter((key) => {
        const mirror = MIRRORED_SETTING_KEYS[key];
        if (sent.has(key) || (mirror !== undefined && sent.has(mirror))) return false;
        sent.add(key);
        return true;
      });
      const identity = deviceOverride({ profileId, deviceId });
      let completed = 0;
      for (const key of deletes) {
        const versions = cachedRowVersions(queryClient, authority, userId, identity, [key]);
        try {
          await deleteAdminSettingValue(userId, key, identity, authority);
        } catch (err) {
          if (!(err instanceof V2ProblemError && err.status === 404)) {
            // A failure without a readable reason (no connection) gets none: the
            // count already says how far the reset got.
            throw new Error(
              t("web.admin.common.users.resetAllStopped", {
                count: deletes.length,
                count_text: deletes.length,
                completed: completed,
                reason: readableErrorText(err, ""),
              }).trimEnd(),
            );
          }
        }
        completed++;
        // Drop each row as its delete lands, not when the loop ends: a key
        // reset before a later failure is gone too, and a save made while the
        // rest of the loop runs must not be dropped with it.
        await dropAdminDeviceOverrideRows(queryClient, authority, {
          userId,
          profileId,
          deviceId,
          keys: [key],
          versions,
        });
      }
      return { completed };
    },
    onSuccess: (_data, variables) => {
      toast.success(t("web.admin.common.users.resetAllDone"));
      invalidateAdminDeviceCaches(queryClient, variables.userId, authority);
      queryClient.invalidateQueries({
        queryKey: adminKeys.deviceDetail(variables.userId, variables.deviceId),
      });
    },
    onError: (err, variables) => {
      invalidateAdminDeviceCaches(queryClient, variables.userId, authority);
      toastSettingWriteError(err, t("web.admin.common.users.resetAllFailed"));
    },
  });
}

export function useAdminDevices() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminKeys.devices(), adminUserScope(context)],
    queryFn: () => listAdminDevices(context ?? captureAdminUserAuthority()),
    enabled: context !== null,
    staleTime: ADMIN_STALE_TIME,
  });
}
export function useAdminDeviceDetail(userId: number, deviceId: string, enabled = true) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminKeys.deviceDetail(userId, deviceId), adminUserScope(context)],
    queryFn: () => getAdminDevice(userId, deviceId, context ?? captureAdminUserAuthority()),
    enabled: enabled && context !== null && userId > 0 && deviceId.length > 0,
    staleTime: ADMIN_STALE_TIME,
  });
}

/** Issues a password reset link. Not retried: each call replaces the
 * account's link, and a delivery the server could not confirm is reported,
 * not repeated. */
export function useIssuePasswordReset() {
  return useMutation({
    retry: false,
    mutationFn: ({ id, delivery }: { id: number; delivery: "email" | "link" }) =>
      issueAdminPasswordReset(id, delivery),
    gcTime: 0,
  });
}

/** Makes another enabled admin the server Owner, then refreshes the account list
 * so the Owner badge and the actions it gates follow. */
export function useTransferOwnership() {
  const client = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      id,
      profileContext,
    }: {
      id: number;
      profileContext: ReturnType<typeof captureAdminUserAuthority>;
    }) => transferAdminUserOwnership(id, profileContext),
    onSuccess: (_data, { profileContext }) => {
      void client.invalidateQueries({ queryKey: adminUsersKey(adminUserScope(profileContext)) });
    },
  });
}

export function useImpersonateUser() {
  return useMutation({
    retry: false,
    mutationFn: ({
      id,
      profileContext,
    }: {
      id: number;
      profileContext: ReturnType<typeof captureAdminUserAuthority>;
    }) => impersonateAdminUser(id, profileContext),
    gcTime: 0,
  });
}

export function useResetAdminDeviceLearnedLimit() {
  const queryClient = useQueryClient();
  const authority = captureAdminUserAuthority();
  return useMutation({
    retry: false,
    mutationFn: ({
      userId,
      deviceId,
      connectionId,
    }: {
      userId: number;
      deviceId: string;
      connectionId: string;
    }) => resetAdminDeviceLearnedLimit(userId, deviceId, connectionId, authority),
    // Returned so the button stays disabled until the refreshed detail lands.
    onSuccess: (_data, variables) =>
      queryClient.invalidateQueries({
        queryKey: adminKeys.deviceDetail(variables.userId, variables.deviceId),
      }),
    onError: () => toast.error(t("web.admin.common.users.clearLearnedLimitFailed")),
  });
}
