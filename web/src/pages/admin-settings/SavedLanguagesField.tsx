import { useId, useState } from "react";

import { SearchableMultiSelect } from "@/components/ui/searchable-select";
import { useAdminProfileMetadataLanguages } from "@/hooks/queries/admin/settings";
import { useT } from "@/i18n";
import { getLanguageName } from "@/lib/languageNames";
import { namedLanguageOptionsFor } from "@/lib/languageOptions";
import { SETTING_KEYS } from "@/lib/settingsContract";

import {
  SETTINGS_CONTROL_WIDTH,
  SettingField,
  SettingFieldRow,
  SettingFieldStatus,
} from "./SettingField";

const ALL = "all";

type Mode = "off" | "selected" | "all";

function languagesOf(value: string): string[] {
  return value === ALL ? [] : value.split(",").filter(Boolean);
}

/** The setting's stored form: sorted, as the server saves it. */
function joinLanguages(languages: readonly string[]): string {
  return [...new Set(languages)].sort().join(",");
}

export interface SavedLanguagesFieldProps {
  /** `metadata.saved_languages`: empty for off, "all", or tags joined with commas. */
  value: string;
  /** The saved value, whose list comes back when the admin returns to it. */
  persistedValue: string;
  onChange: (value: string) => void;
  dirty?: boolean;
  managedByEnv?: string;
}

/**
 * Which languages refreshes save the providers' titles and descriptions in.
 * Choosing "Selected languages" starts from the ones profiles already use.
 */
export function SavedLanguagesField({
  value,
  persistedValue,
  onChange,
  dirty,
  managedByEnv,
}: SavedLanguagesFieldProps) {
  const t = useT();
  const pickerId = useId();
  const descriptionId = useId();
  const profileLanguages = useAdminProfileMetadataLanguages();
  const inUse = profileLanguages.data?.languages ?? [];
  // An empty list is stored as off, so the field remembers the value it staged
  // while the admin is still choosing. Any other value came from elsewhere, such
  // as Discard, and shows as saved.
  const [staged, setStaged] = useState<string | null>(null);
  const choosing = staged !== null && staged === value;
  const selected = languagesOf(value);
  const mode: Mode = value === ALL ? "all" : selected.length > 0 || choosing ? "selected" : "off";

  const choose = (languages: readonly string[]) => {
    const list = joinLanguages(languages);
    setStaged(list);
    onChange(list);
  };

  const setMode = (next: string) => {
    if (next === "selected") {
      const saved = languagesOf(persistedValue);
      choose(saved.length > 0 ? saved : inUse);
    } else {
      setStaged(null);
      onChange(next === "all" ? ALL : "");
    }
  };

  const options = namedLanguageOptionsFor(SETTING_KEYS.CATALOG_METADATA_LANGUAGE, null, [
    ...inUse,
    ...selected,
  ])
    .sort((a, b) => a.label.localeCompare(b.label))
    .map((option) => option.value);

  return (
    <>
      <SettingField
        label={t("web.admin.settings.libraryMetadata.general.savedLanguages.label")}
        type="select"
        description={t("web.admin.settings.libraryMetadata.general.savedLanguages.description")}
        status={
          mode === "all" ? (
            <SettingFieldStatus tone="muted">
              {t("web.admin.settings.libraryMetadata.general.savedLanguages.allSize")}
            </SettingFieldStatus>
          ) : undefined
        }
        value={mode}
        onChange={setMode}
        options={[
          {
            value: "off",
            label: t("web.admin.settings.libraryMetadata.general.savedLanguages.off"),
          },
          {
            value: "selected",
            // Its list starts from the languages profiles use.
            disabled: profileLanguages.isLoading,
            label: t("web.admin.settings.libraryMetadata.general.savedLanguages.selected"),
          },
          {
            value: "all",
            label: t("web.admin.settings.libraryMetadata.general.savedLanguages.all"),
          },
        ]}
        dirty={dirty}
        managedByEnv={managedByEnv}
      />
      {mode === "selected" ? (
        <SettingFieldRow
          label={t("web.admin.settings.libraryMetadata.general.savedLanguages.list.label")}
          htmlFor={pickerId}
          description={t(
            "web.admin.settings.libraryMetadata.general.savedLanguages.list.description",
          )}
          descriptionId={descriptionId}
          status={
            selected.length === 0 ? (
              <SettingFieldStatus tone="warn">
                {t("web.admin.settings.libraryMetadata.general.savedLanguages.list.empty")}
              </SettingFieldStatus>
            ) : undefined
          }
        >
          <div className={SETTINGS_CONTROL_WIDTH}>
            <SearchableMultiSelect
              id={pickerId}
              describedBy={descriptionId}
              options={options}
              value={selected}
              onChange={choose}
              getLabel={getLanguageName}
              placeholder={t(
                "web.admin.settings.libraryMetadata.general.savedLanguages.list.placeholder",
              )}
              disabled={managedByEnv != null}
            />
          </div>
        </SettingFieldRow>
      ) : null}
    </>
  );
}
