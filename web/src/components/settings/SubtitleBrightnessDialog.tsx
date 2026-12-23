import { useRef, useState } from "react";
import { toast } from "sonner";
import { v2ErrorText } from "@/api/v2/request";
import { SubtitleBrightnessFields } from "@/components/settings/SubtitleBrightnessFields";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useT } from "@/i18n";
import type { SubtitleBrightness } from "@/lib/subtitleBrightness";

interface SubtitleBrightnessDialogProps {
  title: string;
  value: SubtitleBrightness;
  onClose: () => void;
  onSave: (value: SubtitleBrightness) => Promise<unknown>;
  onReset?: () => Promise<unknown>;
  saveError?: string;
  resetError?: string;
}

export function SubtitleBrightnessDialog({
  title,
  value,
  onClose,
  onSave,
  onReset,
  saveError,
  resetError,
}: SubtitleBrightnessDialogProps) {
  const t = useT();
  const [patch, setPatch] = useState<Partial<SubtitleBrightness>>({});
  const [pending, setPending] = useState(false);
  const opener = useRef<HTMLElement | null>(null);
  const dirty = Object.keys(patch).length > 0;

  async function submit(request: () => Promise<unknown>, errorMessage?: string) {
    setPending(true);
    try {
      await request();
      onClose();
    } catch (error) {
      if (errorMessage) toast.error(v2ErrorText(error, errorMessage));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !pending && onClose()}>
      <DialogContent
        onOpenAutoFocus={() => {
          const active = document.activeElement;
          if (active instanceof HTMLElement) opener.current = active;
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          opener.current?.focus();
        }}
      >
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            {t("web.settings.subtitlePanel.brightnessDescription")}
          </DialogDescription>
        </DialogHeader>
        <SubtitleBrightnessFields
          value={{ ...value, ...patch }}
          disabled={pending}
          onChange={(range, next) =>
            setPatch((previous) => {
              const update = { ...previous };
              if (next === value[range]) delete update[range];
              else update[range] = next;
              return update;
            })
          }
        />
        <DialogFooter>
          {onReset && (
            <Button
              variant="outline"
              disabled={pending}
              onClick={() => void submit(onReset, resetError)}
            >
              {t("web.settings.resetButton.label")}
            </Button>
          )}
          <Button
            disabled={pending}
            onClick={() => {
              if (dirty) void submit(() => onSave({ ...value, ...patch }), saveError);
              else onClose();
            }}
          >
            {t("common.save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
