import { SettingRow } from "@/components/settings/SettingRow";
import { NextUpSelect } from "@/components/settings/NextUpSelect";
import { useNextUpChoice } from "@/components/settings/useNextUpChoice";
import { useT } from "@/i18n";
import { settingDescription } from "@/lib/settingsText";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";

/**
 * The Show Next Up row: Off, or how long before the end of the file Next Up
 * opens. Off is offered only where the server defines next_up_enabled.
 */
export function NextUpPromptSetting({
  enabled,
  seconds,
  offOffered,
  disabled,
  save,
}: {
  enabled: boolean;
  seconds: number;
  offOffered: boolean;
  /**
   * Held until the capabilities and values arrive, also when either read
   * fails: a failed read means unknown, not old or default. Until then a choice
   * would not know whether to write next_up_enabled (so a seconds choice could
   * leave Next Up off), the row could show a lead time while Next Up is off,
   * and a device override would go uncleared.
   */
  disabled: boolean;
  /** The profile writer, which also clears a device override on the key. */
  save: (key: SettingKey, value: unknown, assertActive: () => void) => Promise<void>;
}) {
  const t = useT();
  const { saving, choose } = useNextUpChoice(offOffered, save);
  return (
    <SettingRow
      label={t("settings.nextUp.title")}
      description={settingDescription(
        SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_NEXT_UP_PROMPT_SECONDS],
      )}
      control={(id) => (
        <NextUpSelect
          id={id}
          enabled={enabled}
          seconds={seconds}
          offOffered={offOffered}
          disabled={disabled || saving}
          onChange={choose}
        />
      )}
    />
  );
}
