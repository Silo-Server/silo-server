import { useState } from "react";
import { X } from "lucide-react";
import type { TVChannel } from "@/api/v2/tv";
import {
  Sheet,
  SheetClose,
  SheetContent,
  SheetDescription,
  SheetTitle,
} from "@/components/ui/sheet";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useT } from "@/i18n";
import { OVER_ARTWORK_BUTTON, type PanelData } from "./panelData";
import { ProgramPanel } from "./ProgramPanel";

interface ProgramSheetProps {
  /** What the sheet shows; null closes it. */
  panel: PanelData | null;
  onClose: () => void;
  /**
   * Where focus goes when the sheet closes: nothing opened it that the dialog
   * could return focus to by itself.
   */
  returnFocusTo?: () => HTMLElement | null;
  nowMs: number;
  timeZone: string;
  onToggleFavorite: (channel: TVChannel) => void;
}

/**
 * A program's details over the page: a panel from the side, or a sheet from
 * the bottom at phone width. It holds focus while it is open, Escape closes
 * it, and focus goes back to what opened it.
 */
export function ProgramSheet({
  panel,
  onClose,
  returnFocusTo,
  nowMs,
  timeZone,
  onToggleFavorite,
}: ProgramSheetProps) {
  const t = useT();
  const wide = useMediaQuery("(min-width: 640px)", true);
  const open = panel !== null;
  // The sheet keeps what it showed while it closes: a sheet whose content
  // goes at the same moment collapses, and its closing never completes.
  const [kept, setKept] = useState(panel);
  if (panel !== null && panel !== kept) setKept(panel);
  const shown = panel ?? kept;

  return (
    <Sheet open={open} onOpenChange={(next) => !next && onClose()}>
      <SheetContent
        side={wide ? "right" : "bottom"}
        showCloseButton={false}
        className={
          wide
            ? "w-full gap-0 overflow-y-auto p-0 sm:max-w-md"
            : "max-h-[88dvh] gap-0 overflow-y-auto rounded-t-2xl p-0"
        }
        onCloseAutoFocus={(event) => {
          // The caller answers with a control that is still on the page: what
          // opened the sheet, or the nearest thing to it when that is gone.
          const target = returnFocusTo?.();
          if (!target?.isConnected) return;
          event.preventDefault();
          target.focus({ preventScroll: true });
        }}
      >
        <SheetTitle className="sr-only">{t("web.tv.detail.title")}</SheetTitle>
        <SheetDescription className="sr-only">{t("web.tv.detail.description")}</SheetDescription>
        {shown ? (
          <ProgramPanel
            panel={shown}
            nowMs={nowMs}
            timeZone={timeZone}
            onToggleFavorite={onToggleFavorite}
            close={
              <SheetClose className={OVER_ARTWORK_BUTTON} aria-label={t("web.ui.close")}>
                <X aria-hidden="true" className="size-4" />
              </SheetClose>
            }
          />
        ) : null}
      </SheetContent>
    </Sheet>
  );
}
