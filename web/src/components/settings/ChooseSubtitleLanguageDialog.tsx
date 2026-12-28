import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { LanguageCodeEntry } from "@/components/settings/LanguageSelect";
import { useT } from "@/i18n";
import { namedLanguageOptionsFor } from "@/lib/languageOptions";
import { SETTING_KEYS } from "@/lib/settingsContract";

interface ChooseSubtitleLanguageDialogProps {
  open: boolean;
  suggestedLanguages?: readonly string[];
  /** Saves the language together with Always on. The list stays open if it rejects. */
  onChoose: (language: string) => Promise<unknown> | void;
  onClose: () => void;
}

/**
 * Asks for a subtitle language when someone picks Always on without one, since
 * Always on has nothing to choose by until a language is set. Closing the list
 * leaves the behavior as it was.
 */
export function ChooseSubtitleLanguageDialog({
  open,
  suggestedLanguages,
  onChoose,
  onClose,
}: ChooseSubtitleLanguageDialogProps) {
  const t = useT();
  const [entering, setEntering] = useState(false);
  const [saving, setSaving] = useState(false);

  function close() {
    setEntering(false);
    onClose();
  }

  async function choose(language: string) {
    setSaving(true);
    try {
      await onChoose(language);
      close();
    } catch {
      // The caller has reported the failed save.
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !next && !saving && close()}>
      <DialogContent className="sm:max-w-sm" aria-describedby={undefined}>
        <DialogHeader>
          <DialogTitle>{t("settings.subtitles.chooseLanguageTitle")}</DialogTitle>
        </DialogHeader>
        <ul className="-mx-2 max-h-[50vh] overflow-y-auto">
          {namedLanguageOptionsFor(
            SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
            undefined,
            suggestedLanguages,
          ).map((option) => (
            <li key={option.value}>
              <Button
                type="button"
                variant="ghost"
                className="w-full justify-start"
                disabled={saving}
                onClick={() => void choose(option.value)}
              >
                {option.label}
              </Button>
            </li>
          ))}
          <li className="border-border/50 mt-1 border-t pt-1">
            <Button
              type="button"
              variant="ghost"
              className="w-full justify-start"
              disabled={saving}
              onClick={() => setEntering(true)}
            >
              {t("web.settings.languageSelect.otherChoice")}
            </Button>
          </li>
        </ul>
        {entering && (
          <LanguageCodeEntry
            disabled={saving}
            onCommit={(language) => void choose(language)}
            onCancel={() => setEntering(false)}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

/** Shown while Always on is set and no language applies. */
export function ChooseSubtitleLanguageNote() {
  const t = useT();
  return (
    <p className="text-[0.8125rem] leading-relaxed text-amber-300/90">
      {t("settings.subtitles.chooseLanguageNote")}
    </p>
  );
}
