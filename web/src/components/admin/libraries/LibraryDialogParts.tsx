import type { ReactNode } from "react";
import { XIcon, type LucideIcon } from "lucide-react";

import { Button } from "@/components/ui/button";
import { DialogClose, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { useT } from "@/i18n";

/** Below sm a library dialog fills the screen; from sm up it is a centered box. */
export const LIBRARY_DIALOG_CLASS =
  "flex flex-col gap-0 overflow-hidden p-0 max-sm:inset-0 max-sm:h-dvh max-sm:max-h-none max-sm:w-dvw max-sm:max-w-none max-sm:translate-x-0 max-sm:translate-y-0 max-sm:rounded-none max-sm:border-0 max-sm:[&>[data-slot=dialog-close]]:hidden";

/** The header of a library dialog. It has its own 44px close button on a phone. */
export function LibraryDialogHeader({
  icon: Icon,
  title,
  description,
}: {
  icon: LucideIcon;
  title: string;
  description: ReactNode;
}) {
  const t = useT();
  return (
    <DialogHeader className="border-border shrink-0 border-b ps-4 pe-2 pt-[calc(0.75rem+env(safe-area-inset-top))] pb-3 sm:px-6 sm:pe-12 sm:pt-4 sm:pb-4">
      <div className="flex items-center gap-3">
        <div className="border-border bg-surface text-primary flex size-10 shrink-0 items-center justify-center rounded-xl border">
          <Icon className="size-5" />
        </div>
        <div className="min-w-0 flex-1 space-y-0.5 text-start">
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription className="text-xs break-words">{description}</DialogDescription>
        </div>
        <DialogClose asChild>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="text-muted-foreground size-11 shrink-0 sm:hidden"
          >
            <XIcon className="size-5" />
            <span className="sr-only">{t("web.ui.close")}</span>
          </Button>
        </DialogClose>
      </div>
    </DialogHeader>
  );
}

/** The buttons of a library dialog, side by side at its end. */
export function LibraryDialogFooter({ children }: { children: ReactNode }) {
  return (
    <div className="border-border flex shrink-0 flex-wrap items-center justify-end gap-2 border-t px-4 pt-3 pb-[calc(0.75rem+env(safe-area-inset-bottom))] sm:gap-y-3 sm:px-6 sm:pt-4 sm:pb-4">
      {children}
    </div>
  );
}
