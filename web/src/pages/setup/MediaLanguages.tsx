import { ChevronDown } from "lucide-react";
import { useId, useMemo, useState } from "react";

import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useAppLanguage, useT } from "@/i18n";
import { SavedLanguagesField } from "@/pages/admin-settings/SavedLanguagesField";
import { SettingField } from "@/pages/admin-settings/SettingField";
import { languageOptions } from "@/player/utils/languageNames";

import { FALLBACK_LANGUAGE_KEY, SAVED_LANGUAGES_KEY } from "./questionKeys";

/**
 * Server-wide metadata language settings that take effect on the first scan:
 * what language missing fields fall back to, and extra languages to keep for
 * other profiles.
 */
export function MediaLanguages({
  form,
  disabled,
}: {
  form: ReturnType<typeof useSettingsForm>;
  disabled: boolean;
}) {
  const t = useT();
  const appLanguage = useAppLanguage();
  const id = useId();
  const [open, setOpen] = useState(false);
  // Mount the inner fields once opened, so the default path skips fetching
  // profile languages while closing and reopening keeps staged choices.
  const [opened, setOpened] = useState(false);

  const fallbackOptions = useMemo(
    () => [
      ...languageOptions()
        .filter((option) => !option.code.includes("-"))
        .map((option) => ({ value: option.code, label: option.label })),
      {
        value: "original",
        label: t("web.admin.settings.libraryMetadata.general.fallbackLanguage.original"),
      },
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps -- appLanguage re-names the options
    [appLanguage, t],
  );

  if (form.isPending || form.loadError) return null;

  function toggle() {
    setOpen((shown) => {
      const next = !shown;
      if (next) setOpened(true);
      return next;
    });
  }

  return (
    <ul className="setup-list setup-media-languages">
      <li>
        <div className="setup-group">
          <h2>
            <button
              type="button"
              aria-expanded={open}
              aria-controls={id}
              aria-describedby={`${id}-hint`}
              onClick={toggle}
            >
              {t("web.setup.media.otherLanguages")}
            </button>
          </h2>
          <p id={`${id}-hint`} className="setup-choice-about">
            {t("web.setup.media.otherLanguagesHint")}
          </p>
          <ChevronDown data-open={open || undefined} aria-hidden="true" />
        </div>
        <div id={id} hidden={!open} className="setup-group-body">
          {opened ? (
            <div className="space-y-5">
              <SettingField
                label={t("web.admin.settings.libraryMetadata.general.fallbackLanguage.label")}
                type="select"
                description={t(
                  "web.admin.settings.libraryMetadata.general.fallbackLanguage.description",
                )}
                value={form.getValue(FALLBACK_LANGUAGE_KEY) || "en"}
                onChange={(value) => form.setValue(FALLBACK_LANGUAGE_KEY, value)}
                options={fallbackOptions}
                disabled={disabled}
                managedByEnv={form.envVar(FALLBACK_LANGUAGE_KEY)}
              />
              <SavedLanguagesField
                value={form.getValue(SAVED_LANGUAGES_KEY)}
                persistedValue={form.getPersistedValue(SAVED_LANGUAGES_KEY)}
                onChange={(value) => form.setValue(SAVED_LANGUAGES_KEY, value)}
                managedByEnv={form.envVar(SAVED_LANGUAGES_KEY)}
              />
            </div>
          ) : null}
        </div>
      </li>
    </ul>
  );
}
