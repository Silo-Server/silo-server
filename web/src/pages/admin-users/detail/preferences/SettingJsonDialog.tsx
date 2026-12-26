import { useId } from "react";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

/** The title while the dialog closes (no key): a format name, not translated. */
const CLOSING_TITLE = "JSON";

/**
 * Raw value editor for settings with no inline control (object-valued ones
 * such as pinned sidebar items or per-library overlays). Saving replaces the
 * stored value wholesale; the caller owns the mutation.
 */
export function SettingJsonDialog({
  settingKey,
  value,
  description,
  saveLabel,
  error,
  onValueChange,
  onCancel,
  onSave,
}: {
  /** The setting key being edited; null closes the dialog. */
  settingKey: string | null;
  value: string;
  description: string;
  saveLabel: string;
  /** Why the last save was refused; the dialog stays open on it. */
  error?: string;
  onValueChange: (value: string) => void;
  onCancel: () => void;
  onSave: () => void;
}) {
  const t = useT();
  const errorId = useId();
  return (
    <Dialog
      open={settingKey !== null}
      onOpenChange={(open) => {
        if (!open) onCancel();
      }}
    >
      <DialogContent className={cn("sm:max-w-2xl", TOUCH_TARGETS)}>
        <DialogHeader>
          <DialogTitle className="font-mono text-sm wrap-anywhere">
            {settingKey ?? CLOSING_TITLE}
          </DialogTitle>
        </DialogHeader>
        <div className="space-y-3">
          <p className="text-muted-foreground text-[0.78125rem]">{description}</p>
          <textarea
            spellCheck={false}
            aria-label={t("web.admin.users.detail.preferences.json.rawValueAria")}
            aria-invalid={error ? true : undefined}
            aria-describedby={error ? errorId : undefined}
            className="border-input bg-background focus:border-foreground/40 min-h-[260px] w-full rounded-md border px-3 py-2 font-mono text-[0.8125rem] leading-relaxed transition-colors outline-none max-sm:text-base"
            value={value}
            onChange={(event) => onValueChange(event.target.value)}
          />
          {/* A toast would sit behind this modal's overlay, so the refusal is said here. */}
          {error ? (
            <p id={errorId} role="alert" className="text-destructive text-sm wrap-anywhere">
              {error}
            </p>
          ) : null}
          <div className="flex flex-wrap justify-end gap-2">
            <Button variant="outline" size="sm" onClick={onCancel}>
              {t("common.cancel")}
            </Button>
            <Button size="sm" onClick={onSave}>
              {saveLabel}
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
