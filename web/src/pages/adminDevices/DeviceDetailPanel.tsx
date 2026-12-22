import { useMemo, useState } from "react";
import { Link } from "react-router";
import { ArrowUpRight } from "lucide-react";
import { DeviceConnections } from "@/components/admin/DeviceConnections";
import {
  type AdminDeviceSetting,
  type AdminUserSettingEntry,
  useAdminDeviceDetail,
  useAdminDeviceOverrides,
  useAdminUserSettings,
  useDeleteAdminUserDeviceSetting,
  useDeleteAllAdminUserDeviceSettingsForDevice,
  useUpdateAdminUserDeviceSetting,
} from "@/hooks/queries/admin/users";
import { useProfilesWithPendingDeviceSettingDelete } from "@/hooks/queries/admin/adminSettingWrites";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import {
  DeviceProfileTabs,
  deviceSettingKeysForPlatform,
  PlatformTile,
  UNKNOWN_PROFILE_ID,
  formatRelative,
  platformLabel,
  type DeviceProfileTabEntry,
} from "@/components/admin/deviceOverrides";
import { useSettingsCapabilities } from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { getSettingDefinition } from "@/lib/settingsDisplay";
import { deviceInheritedValue } from "@/lib/inheritedSettingValue";
import { AdminSubtitleAppearanceDialog } from "@/components/admin/AdminSubtitleAppearanceDialog";
import { AdminSubtitleBrightnessDialog } from "@/components/admin/AdminSubtitleBrightnessDialog";
import { useT } from "@/i18n";
import { formatAppVersion } from "@/lib/appVersion";
import { formatDateTime } from "@/lib/datetime";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { SeparatedRow, SettingsScopeControl } from "./detailParts";

export function DeviceDetailPanel({
  userId,
  deviceId,
  initialProfileId,
}: {
  userId: number;
  deviceId: string;
  initialProfileId: string | null;
}) {
  const t = useT();
  useDateTimeFormat();
  // The detail endpoint supplies registration metadata — device name, owner,
  // which profiles have ever used it — which is not a setting and has no
  // canonical equivalent. The overrides themselves come from the canonical
  // values API, because the detail endpoint's `settings` array still reports
  // the legacy device-settings table that nothing writes to any more.
  const { data, isLoading } = useAdminDeviceDetail(userId, deviceId);
  const appVersion = formatAppVersion(data?.client_version, data?.client_build);
  const { data: overrides } = useAdminDeviceOverrides(userId, deviceId);
  // Both hooks read the same cached list. Wait for it even when the initial
  // request is paused, so an inherited edit never starts from app defaults.
  const {
    data: storedSettings,
    isPending: storedSettingsPending,
    isError: storedSettingsError,
    isFetching: storedSettingsFetching,
    refetch: refetchStoredSettings,
  } = useAdminUserSettings(userId);
  const capabilities = useSettingsCapabilities();
  const manifestRevision = capabilities.data?.manifest_revision;
  const capabilitiesError = manifestRevision === undefined && capabilities.isError;
  const settingsReady =
    !storedSettingsPending && !storedSettingsError && manifestRevision !== undefined;
  const supportsSetting = (key: string) => {
    const definition = getSettingDefinition(key);
    return settingsReady && (!definition || manifestRevision >= definition.introducedIn);
  };
  const updateSetting = useUpdateAdminUserDeviceSetting();
  const deleteSetting = useDeleteAdminUserDeviceSetting();
  const deleteProfileOverrides = useDeleteAllAdminUserDeviceSettingsForDevice();
  const pendingBrightnessResets = useProfilesWithPendingDeviceSettingDelete(
    userId,
    deviceId,
    SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS,
  );
  const isEditPending = (setting: AdminDeviceSetting) =>
    setting.key === SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS &&
    pendingBrightnessResets.includes(setting.profile_id);
  const settingTarget = (setting: AdminDeviceSetting) => ({
    userId,
    profileId: setting.profile_id,
    deviceId: setting.device_id,
    key: setting.key,
  });
  const savePanelSetting = async (setting: AdminDeviceSetting, value: string) => {
    if (!supportsSetting(setting.key)) throw new Error("Setting is unavailable");
    if (isEditPending(setting)) throw new Error("Setting reset is pending");
    await updateSetting.mutateAsync({ ...settingTarget(setting), value });
  };
  const resetPanelSetting = async (setting: AdminDeviceSetting) => {
    if (!supportsSetting(setting.key)) throw new Error("Setting is unavailable");
    await deleteSetting.mutateAsync(settingTarget(setting));
  };
  const [settingToReset, setSettingToReset] = useState<AdminDeviceSetting | null>(null);
  const [profileToReset, setProfileToReset] = useState<{ id: string; name: string } | null>(null);
  if (!settingsReady) {
    if (settingToReset !== null) setSettingToReset(null);
    if (profileToReset !== null) setProfileToReset(null);
  }
  // The row the editor opened on: a real override or a synthesized default
  // row from the manifest. The subtitle appearance editor reads the live row
  // for the same target below, so it sees an override its own save created.
  const [jsonEditor, setJsonEditor] = useState<{ setting: AdminDeviceSetting } | null>(null);
  const [jsonValue, setJsonValue] = useState("");
  const closeJsonEditor = () => {
    setJsonEditor(null);
    setJsonValue("");
  };
  // When on, the profile tabs render every device-scoped setting from the
  // manifest — not just the ones currently overridden — so the admin can
  // create overrides on settings that haven't been touched yet.
  const [showAllSettings, setShowAllSettings] = useState(true);

  const profileTabs = useMemo<DeviceProfileTabEntry[]>(() => {
    if (!data || manifestRevision === undefined) return [];
    const grouped = new Map<string, DeviceProfileTabEntry>();
    // Registered profiles come first so a profile that has used the device but
    // overridden nothing still gets a (possibly empty) tab.
    for (const profile of data.profiles ?? []) {
      const profileId = profile.profile_id || UNKNOWN_PROFILE_ID;
      grouped.set(profileId, {
        profileId,
        profileName: profile.profile_name || profileId,
        settings: [],
      });
    }
    for (const setting of overrides) {
      const definition = getSettingDefinition(setting.key);
      if (definition && manifestRevision < definition.introducedIn) continue;
      const profileId = setting.profile_id || UNKNOWN_PROFILE_ID;
      const existing = grouped.get(profileId);
      if (existing) {
        existing.settings.push(setting);
      } else {
        grouped.set(profileId, {
          profileId,
          profileName: setting.profile_name || profileId,
          settings: [setting],
        });
      }
    }
    return Array.from(grouped.values());
  }, [data, overrides, manifestRevision]);

  if (isLoading) {
    return (
      <div className="space-y-4 p-5">
        <Skeleton className="h-16 w-full rounded-md" />
        <Skeleton className="h-32 w-full rounded-md" />
        <Skeleton className="h-32 w-full rounded-md" />
      </div>
    );
  }

  if (!data) {
    return (
      <div className="flex min-h-[320px] flex-col items-center justify-center gap-1 text-center">
        <div className="text-foreground text-sm font-medium">
          {t("web.admin.devices.detail.notFoundTitle")}
        </div>
        <div className="text-muted-foreground max-w-xs text-xs">
          {t("web.admin.devices.detail.notFoundBody")}
        </div>
      </div>
    );
  }

  const editorOverride = jsonEditor
    ? overrides.find(
        (setting) =>
          setting.key === jsonEditor.setting.key &&
          (setting.profile_id || UNKNOWN_PROFILE_ID) ===
            (jsonEditor.setting.profile_id || UNKNOWN_PROFILE_ID),
      )
    : undefined;

  // Counted from the canonical rows rather than the endpoint's override_count,
  // which is computed over the legacy table and would disagree with the rows
  // rendered below.
  const totalOverrides = overrides.length;
  const forceAllSettings = totalOverrides === 0;
  const effectiveShowAllSettings = forceAllSettings || showAllSettings;
  return (
    <div className="space-y-5">
      <ConfirmDialog
        open={settingToReset !== null}
        onOpenChange={(open) => {
          if (!open) setSettingToReset(null);
        }}
        title={t("web.admin.devices.resetSetting.title")}
        description={t("web.admin.devices.resetSetting.description")}
        confirmLabel={t("web.admin.devices.resetSetting.confirm")}
        variant="destructive"
        onConfirm={() => {
          if (settingToReset && supportsSetting(settingToReset.key)) {
            deleteSetting.mutate(settingTarget(settingToReset));
          }
          setSettingToReset(null);
        }}
      />

      <ConfirmDialog
        open={profileToReset !== null}
        onOpenChange={(open) => {
          if (!open) setProfileToReset(null);
        }}
        title={
          profileToReset
            ? t("web.admin.devices.resetProfile.title", { name: profileToReset.name })
            : t("web.admin.devices.resetProfile.titleFallback")
        }
        description={t("web.admin.devices.resetProfile.description")}
        confirmLabel={t("web.admin.devices.resetProfile.confirm")}
        variant="destructive"
        onConfirm={() => {
          if (profileToReset && settingsReady) {
            deleteProfileOverrides.mutate({
              userId: data.user_id,
              profileId: profileToReset.id,
              deviceId: data.device_id,
              // There is no bulk canonical reset route; the mutation issues one
              // delete per key, so it needs the keys that actually exist.
              keys: overrides
                .filter(
                  (setting) =>
                    (setting.profile_id || UNKNOWN_PROFILE_ID) === profileToReset.id &&
                    supportsSetting(setting.key),
                )
                .map((setting) => setting.key),
            });
          }
          setProfileToReset(null);
        }}
      />

      {jsonEditor?.setting.key === SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE &&
        supportsSetting(jsonEditor.setting.key) && (
          <AdminSubtitleAppearanceDialog
            setting={editorOverride ?? jsonEditor.setting}
            isOverride={editorOverride !== undefined}
            onClose={closeJsonEditor}
            onSave={savePanelSetting}
            onReset={resetPanelSetting}
            inherited={inheritedDeviceSettingValue(jsonEditor.setting, storedSettings)}
          />
        )}

      {jsonEditor?.setting.key === SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS &&
        supportsSetting(jsonEditor.setting.key) && (
          <AdminSubtitleBrightnessDialog
            setting={
              editorOverride ?? {
                ...jsonEditor.setting,
                value: inheritedDeviceSettingValue(jsonEditor.setting, storedSettings),
              }
            }
            isOverride={editorOverride !== undefined}
            onClose={closeJsonEditor}
            onSave={savePanelSetting}
            onReset={resetPanelSetting}
          />
        )}

      <Dialog
        open={
          jsonEditor !== null &&
          supportsSetting(jsonEditor.setting.key) &&
          jsonEditor.setting.key !== SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE &&
          jsonEditor.setting.key !== SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS
        }
        onOpenChange={(open) => {
          if (!open) closeJsonEditor();
        }}
      >
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle className="font-mono text-sm">
              {jsonEditor?.setting.key ?? t("web.admin.devices.jsonEditor.titleFallback")}
            </DialogTitle>
          </DialogHeader>
          <div className="space-y-3">
            <p className="text-muted-foreground text-[0.78125rem]">
              {t("web.admin.devices.jsonEditor.help")}
            </p>
            <textarea
              spellCheck={false}
              className="border-input bg-background focus:border-foreground/40 min-h-[260px] w-full rounded-md border px-3 py-2 font-mono text-[0.8125rem] leading-relaxed transition-colors outline-none"
              value={jsonValue}
              onChange={(event) => setJsonValue(event.target.value)}
            />
            <div className="flex justify-end gap-2">
              <Button variant="outline" size="sm" onClick={closeJsonEditor}>
                {t("common.cancel")}
              </Button>
              <Button
                size="sm"
                onClick={() => {
                  if (!jsonEditor || !supportsSetting(jsonEditor.setting.key)) return;
                  updateSetting.mutate(
                    { ...settingTarget(jsonEditor.setting), value: jsonValue },
                    {
                      onSuccess: () => closeJsonEditor(),
                    },
                  );
                }}
              >
                {t("web.admin.devices.jsonEditor.save")}
              </Button>
            </div>
          </div>
        </DialogContent>
      </Dialog>

      <header className="flex flex-wrap items-start justify-between gap-4">
        <div className="flex min-w-0 items-start gap-3">
          <PlatformTile kind={data.platform_kind} size="lg" />
          <div className="min-w-0 space-y-1">
            <h1
              dir="auto"
              className="text-foreground text-xl leading-tight font-semibold wrap-anywhere sm:text-2xl"
            >
              {data.device_name || t("web.admin.devices.unnamedDevice")}
            </h1>
            <SeparatedRow
              separatorClassName="text-muted-foreground/40"
              className="text-muted-foreground text-sm"
            >
              <bdi className="text-foreground/85 font-medium">{data.username}</bdi>
              <span>{platformLabel(data.device_platform)}</span>
              {appVersion ? <bdi className="tabular-nums">{appVersion}</bdi> : null}
              <span title={data.last_updated ? formatDateTime(data.last_updated) : undefined}>
                {t("web.admin.devices.detail.lastActive", {
                  time: formatRelative(data.last_updated),
                })}
              </span>
              <span className="font-mono text-xs">{data.device_id}</span>
            </SeparatedRow>
          </div>
        </div>
        <Button variant="outline" size="sm" asChild>
          <Link to={`/admin/users/${data.user_id}`}>
            {t("web.admin.devices.detail.openUser")}
            <ArrowUpRight aria-hidden="true" className="h-3 w-3" />
          </Link>
        </Button>
      </header>

      <DeviceConnections device={data} />

      {settingsReady ? (
        <section className="surface-panel overflow-hidden rounded-2xl border-0">
          <div className="flex flex-wrap items-center justify-between gap-2 px-4 pt-4 pb-1">
            <h2 className="text-foreground text-base font-semibold">
              {t("web.admin.devices.detail.settingsTitle")}
            </h2>
            <SettingsScopeControl
              showAllSettings={effectiveShowAllSettings}
              totalSettings={
                deviceSettingKeysForPlatform(
                  data.device_platform,
                  manifestRevision,
                  overrides.map((setting) => setting.key),
                ).length
              }
              overrideCount={totalOverrides}
              disabled={profileTabs.length === 0}
              lockToAllSettings={forceAllSettings}
              onChange={setShowAllSettings}
            />
          </div>
          {profileTabs.length === 0 ? (
            <div className="px-5 py-5 sm:px-6">
              <div className="border-border/60 rounded-md border border-dashed px-6 py-12 text-center">
                <p className="text-foreground text-sm font-medium">
                  {t("web.admin.devices.detail.noProfilesTitle")}
                </p>
                <p className="text-muted-foreground mx-auto mt-1 max-w-sm text-xs leading-relaxed">
                  {t("web.admin.devices.detail.noProfilesBody")}
                </p>
              </div>
            </div>
          ) : (
            <DeviceProfileTabs
              key={initialProfileId ?? "default"}
              profiles={profileTabs}
              initialProfileId={initialProfileId}
              showAllSettings={effectiveShowAllSettings}
              manifestRevision={manifestRevision}
              storedSettings={storedSettings}
              device={{
                userId: data.user_id,
                deviceId: data.device_id,
                deviceName: data.device_name,
                devicePlatform: data.device_platform,
              }}
              deviceStaleDays={daysSince(data.last_updated)}
              onResetProfile={(profileId, profileName) =>
                setProfileToReset({ id: profileId, name: profileName })
              }
              onEditJson={(setting) => {
                if (!supportsSetting(setting.key) || isEditPending(setting)) return;
                setJsonEditor({ setting });
                setJsonValue(setting.value);
              }}
              onResetSetting={(setting) => setSettingToReset(setting)}
              onChangeSetting={(setting, value) => {
                if (supportsSetting(setting.key)) {
                  updateSetting.mutate({ ...settingTarget(setting), value });
                }
              }}
              updatePending={updateSetting.isPending}
              resetPending={deleteProfileOverrides.isPending}
              isEditPending={isEditPending}
            />
          )}
        </section>
      ) : storedSettingsError || capabilitiesError ? (
        <div
          role="alert"
          className="flex min-h-[320px] flex-col items-center justify-center gap-1 text-center"
        >
          <div className="text-foreground text-sm font-medium">
            {t("web.admin.devices.detail.loadErrorTitle")}
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="mt-2"
            disabled={
              (storedSettingsError && storedSettingsFetching) ||
              (capabilitiesError && capabilities.isFetching)
            }
            onClick={() => {
              if (storedSettingsError) void refetchStoredSettings();
              if (capabilitiesError) void capabilities.refetch();
            }}
          >
            {t("common.retry")}
          </Button>
        </div>
      ) : (
        <div className="space-y-4 p-5">
          <Skeleton className="h-16 w-full rounded-md" />
          <Skeleton className="h-32 w-full rounded-md" />
        </div>
      )}
    </div>
  );
}

/** Whole days since an instant, or null when it is unknown. */
function daysSince(iso: string): number | null {
  const at = Date.parse(iso);
  return Number.isNaN(at) ? null : Math.floor((Date.now() - at) / 86_400_000);
}

/** Resolve the editor's fallback from the current profile settings. */
function inheritedDeviceSettingValue(
  setting: AdminDeviceSetting,
  storedSettings: readonly AdminUserSettingEntry[],
): string {
  const profileEntries = storedSettings.filter(
    (entry) => entry.profile_id === setting.profile_id && entry.scope === "profile",
  );
  return deviceInheritedValue(setting.key, setting.profile_name ?? "", profileEntries).raw;
}
