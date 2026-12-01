import { createContext, useContext, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

// One fixed stack at the bottom of the screen that every editor on the page
// with unsaved changes adds its bar to, so two dirty editors (a season and one
// of its episodes) show two bars instead of one on top of the other.
const SlotContext = createContext<HTMLElement | null>(null);

const STACK_CLASS =
  "pointer-events-none fixed inset-x-0 bottom-0 z-40 flex flex-col items-stretch gap-2 px-[max(1rem,env(safe-area-inset-left,0px))] pb-[calc(1rem+env(safe-area-inset-bottom,0px))] sm:inset-x-auto sm:end-6 sm:bottom-6 sm:items-end sm:px-0 sm:pb-0";

export function FloatingSaveBarSlot({ children }: { children: ReactNode }) {
  const [slot, setSlot] = useState<HTMLElement | null>(null);
  return (
    <SlotContext.Provider value={slot}>
      {children}
      <div ref={setSlot} className={STACK_CLASS} />
    </SlotContext.Provider>
  );
}

export function FloatingSaveBar({
  title,
  saving,
  disabled,
  onDiscard,
  onSave,
  saveLabel,
  savingLabel,
}: {
  title: string;
  saving: boolean;
  disabled: boolean;
  onDiscard: () => void;
  onSave: () => void;
  /** Replaces "Save Changes", e.g. "Apply Poster" for a chosen image. */
  saveLabel?: string;
  savingLabel?: string;
}) {
  const t = useT();
  const slot = useContext(SlotContext);
  const bar = (
    <div
      role="region"
      aria-label={t("web.item.editMetadata.saveBar.label", { title })}
      className={cn(
        "bg-popover text-popover-foreground border-border pointer-events-auto flex items-center gap-2 rounded-xl border py-2 ps-4 pe-2 shadow-2xl shadow-black/40 sm:w-[26rem] sm:gap-3",
        "animate-in fade-in slide-in-from-bottom-2 motion-reduce:animate-none",
      )}
    >
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm font-medium">
          {t("web.item.editMetadata.saveBar.title")}
        </div>
        <div className="text-muted-foreground truncate text-xs">{title}</div>
      </div>
      <Button variant="outline" size="sm" onClick={onDiscard} disabled={saving}>
        {t("web.shell.unsavedChanges.discard")}
      </Button>
      <Button
        size="sm"
        onClick={onSave}
        disabled={disabled}
        aria-label={
          saving
            ? (savingLabel ?? t("web.item.dialog.saving"))
            : (saveLabel ?? t("web.item.editMetadata.saveChanges"))
        }
      >
        {saving ? (
          (savingLabel ?? t("web.item.dialog.saving"))
        ) : saveLabel ? (
          saveLabel
        ) : (
          <>
            <span className="sm:hidden">{t("web.item.editMetadata.saveBar.saveShort")}</span>
            <span className="max-sm:hidden">{t("web.item.editMetadata.saveChanges")}</span>
          </>
        )}
      </Button>
    </div>
  );
  if (slot) return createPortal(bar, slot);
  return <div className={STACK_CLASS}>{bar}</div>;
}
