import { useEffect, useRef, useState } from "react";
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
  const other = useRef<HTMLButtonElement>(null);
  // Opened a moment after the behavior list closes, once that list has returned
  // focus to its control, so closing this one can return it there too.
  const control = useRef<Element | null>(null);
  const [settled, setSettled] = useState(false);
  useEffect(() => {
    const timer = setTimeout(() => setSettled(open));
    return () => clearTimeout(timer);
  }, [open]);

  function stopEntering() {
    setEntering(false);
    other.current?.focus();
  }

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
    <Dialog open={open && settled} onOpenChange={(next) => !next && !saving && close()}>
      <DialogContent
        // Above the welcome tour, which also asks.
        className="z-[80] sm:max-w-sm"
        overlayClassName="z-[80]"
        aria-describedby={undefined}
        onOpenAutoFocus={() => {
          control.current = document.activeElement;
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          if (control.current instanceof HTMLElement) control.current.focus();
        }}
        onEscapeKeyDown={(event) => {
          if (!entering) return;
          event.preventDefault();
          stopEntering();
        }}
      >
        <DialogHeader>
          <DialogTitle>{t("settings.subtitles.chooseLanguageTitle")}</DialogTitle>
        </DialogHeader>
        {/* The padding keeps the scroll area from cutting off a focus ring. */}
        <ul className="-mx-3 max-h-[50vh] overflow-y-auto p-1">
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
              ref={other}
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
            onCancel={stopEntering}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

/** Says that no preferred subtitle language applies. Off doesn't use one, so it isn't shown there. */
export function ChooseSubtitleLanguageNote({ id }: { id?: string }) {
  const t = useT();
  return (
    <p id={id} className="text-[0.8125rem] leading-relaxed text-amber-300/90">
      {t("settings.subtitles.chooseLanguageNote")}
    </p>
  );
}
