import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useRestartKeys } from "@/hooks/useRestartKeys";
import { useT } from "@/i18n";
import { FieldGroup } from "./FieldGroup";
import { SettingField } from "./SettingField";
import {
  PARTY_GUEST_KEYS,
  PARTY_GUESTS_ENABLED_KEY,
  PARTY_MAX_GUESTS_KEY,
} from "./playbackSettings.keys";

type SettingsForm = Pick<ReturnType<typeof useSettingsForm>, "getValue" | "setValue">;

/** Whether hosts may invite people without an account to a Watch Party, and how many. */
export function PartyGuestsGroup({ form }: { form: SettingsForm }) {
  const t = useT();
  const restartKeys = useRestartKeys();
  return (
    <FieldGroup
      label={t("web.admin.playback.partyGuests.title")}
      restartAll={PARTY_GUEST_KEYS.every((key) => restartKeys.has(key))}
    >
      <SettingField
        label={t("web.admin.playback.partyGuests.enabled")}
        type="toggle"
        description={t("web.admin.playback.partyGuests.enabledHelp")}
        value={form.getValue(PARTY_GUESTS_ENABLED_KEY)}
        onChange={(v) => form.setValue(PARTY_GUESTS_ENABLED_KEY, v)}
        restartRequired={restartKeys.has(PARTY_GUESTS_ENABLED_KEY)}
      />
      <SettingField
        label={t("web.admin.playback.partyGuests.max")}
        type="number"
        description={t("web.admin.playback.partyGuests.maxHelp")}
        value={form.getValue(PARTY_MAX_GUESTS_KEY)}
        onChange={(v) => form.setValue(PARTY_MAX_GUESTS_KEY, v)}
        restartRequired={restartKeys.has(PARTY_MAX_GUESTS_KEY)}
      />
    </FieldGroup>
  );
}
