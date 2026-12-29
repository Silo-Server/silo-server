import { useState } from "react";

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { useUpdateServerSettings } from "@/hooks/queries/admin/settings";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { MARKER_SHARING_DISCLOSURE_KEY } from "@/lib/markers";

import { SettingField, SettingFieldStatus } from "./SettingField";

const SHARE_BY_DEFAULT_KEY = "markers.share_by_default";

/**
 * Whether a marker plugin that asks to share starts with sharing on. It saves
 * at once, like the provider tiles beside it. Saving "false" also clears the
 * sharing switches of every installed plugin that asks to share, and saving
 * "true" again restores none of them, so turning it off asks first.
 */
export function MarkerShareDefault({ form }: { form: ReturnType<typeof useSettingsForm> }) {
  const t = useT();
  const updateSettings = useUpdateServerSettings();
  const [confirmingOff, setConfirmingOff] = useState(false);

  // An unread setting must not show as off.
  if (form.loadError) return null;

  // The mutation surfaces the API error, and the switch keeps the saved value.
  const save = (value: string) => updateSettings.mutate({ [SHARE_BY_DEFAULT_KEY]: value });

  return (
    <>
      <SettingField
        label={t("web.admin.settings.markers.shareDefault.label")}
        type="toggle"
        description={t("web.admin.settings.markers.shareDefault.description")}
        status={
          <SettingFieldStatus tone="muted">{t(MARKER_SHARING_DISCLOSURE_KEY)}</SettingFieldStatus>
        }
        value={form.getPersistedValue(SHARE_BY_DEFAULT_KEY)}
        onChange={(value) => (value === "true" ? save(value) : setConfirmingOff(true))}
        disabled={updateSettings.isPending}
        managedByEnv={form.envVar(SHARE_BY_DEFAULT_KEY)}
      />
      <AlertDialog open={confirmingOff} onOpenChange={setConfirmingOff}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              {t("web.admin.settings.markers.shareDefault.offTitle")}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {t("web.admin.settings.markers.shareDefault.offDescription")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
            <AlertDialogAction onClick={() => save("false")}>
              {t("web.admin.settings.markers.shareDefault.offConfirm")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
