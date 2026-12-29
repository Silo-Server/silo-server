import { Switch } from "@/components/ui/switch";
import { useAIProviders } from "@/hooks/queries/admin/aiProviders";
import { useT } from "@/i18n";
import { useWatchCompanionCapability } from "@/player/companion/useWatchCompanion";

import { SettingCard, SWITCH_TOUCH_TARGET } from "./SettingCard";
import { settingDescriptionId } from "./settingDescriptionId";
import type { LibrarySettingsController } from "./useLibrarySettings";

/**
 * The library's consent switch for Understory's recaps and Ask. Nothing
 * reads it while the server's dialogue capability is not available, so the card
 * is absent then, and the form leaves the saved value alone.
 */
export function LibraryDialogueCard({ form }: { form: LibrarySettingsController }) {
  const capability = useWatchCompanionCapability(true);
  if (!form.settingSupport.dialogue || capability.data?.state !== "available") return null;
  return <DialogueSwitch form={form} noTextProvider={capability.data.text_provider === "none"} />;
}

function DialogueSwitch({
  form,
  noTextProvider,
}: {
  form: LibrarySettingsController;
  /**
   * The server read its AI settings and found no text provider, so no recap or
   * question sends text.
   */
  noTextProvider: boolean;
}) {
  const t = useT();
  const providers = useAIProviders();
  const enabled = form.dialogueEnabled;
  const provider = noTextProvider
    ? undefined
    : providers.data?.providers.find((candidate) => candidate.used_by.includes("text"));
  return (
    <SettingCard
      htmlFor="dialogue-processing-switch"
      title={t("web.admin.common.libraryEditor.advanced.dialogueProcessing")}
      description={
        provider
          ? t("web.admin.common.libraryEditor.advanced.dialogueAskWithProviderDescription", {
              provider: provider.name,
            })
          : t("web.admin.common.libraryEditor.advanced.dialogueAskWithProviderUnnamedDescription")
      }
      footer={
        noTextProvider ? (
          <p className="text-warning text-xs">
            {enabled
              ? t("web.admin.common.libraryEditor.advanced.dialogueProcessingNoProviderEnabled")
              : t("web.admin.common.libraryEditor.advanced.dialogueProcessingUnavailable")}
          </p>
        ) : null
      }
    >
      <Switch
        id="dialogue-processing-switch"
        aria-describedby={settingDescriptionId("dialogue-processing-switch")}
        className={SWITCH_TOUCH_TARGET}
        checked={enabled}
        disabled={noTextProvider && !enabled}
        onCheckedChange={form.setDialogueEnabled}
      />
    </SettingCard>
  );
}
