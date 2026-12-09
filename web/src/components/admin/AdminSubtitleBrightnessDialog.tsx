import { SubtitleBrightnessDialog } from "@/components/settings/SubtitleBrightnessDialog";
import type { AdminDeviceSetting } from "@/hooks/queries/admin/users";
import { useT } from "@/i18n";
import { parseSubtitleBrightness } from "@/lib/subtitleBrightness";

interface AdminSubtitleBrightnessDialogProps {
  setting: AdminDeviceSetting;
  isOverride: boolean;
  onClose: () => void;
  onSave: (setting: AdminDeviceSetting, value: string) => Promise<unknown>;
  onReset: (setting: AdminDeviceSetting) => Promise<unknown>;
}

export function AdminSubtitleBrightnessDialog({
  setting,
  isOverride,
  onClose,
  onSave,
  onReset,
}: AdminSubtitleBrightnessDialogProps) {
  const t = useT();
  return (
    <SubtitleBrightnessDialog
      title={t("web.admin.devices.subtitleBrightnessTitle")}
      value={parseSubtitleBrightness(setting.value)}
      onClose={onClose}
      onSave={(value) => onSave(setting, JSON.stringify(value))}
      onReset={isOverride ? () => onReset(setting) : undefined}
    />
  );
}
