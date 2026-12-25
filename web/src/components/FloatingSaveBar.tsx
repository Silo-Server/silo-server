import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { keepToastsAbove } from "@/lib/toastClearance";
import { cn } from "@/lib/utils";

// One container that every inline editor with unsaved changes adds its bar to,
// so two dirty editors (e.g. text edits and a chosen image) show two bars
// instead of one on top of the other. In a page the stack floats at the bottom
// end corner; in a dialog it docks cleanly as the dialog's footer bar.
interface SlotContextValue {
  slot: HTMLElement | null;
  docked: boolean;
  register: () => () => void;
}

const SlotContext = createContext<SlotContextValue | null>(null);

const STACK_CLASS =
  "pointer-events-none fixed inset-x-0 bottom-0 z-40 flex flex-col items-stretch gap-2 px-[max(1rem,env(safe-area-inset-left,0px))] pb-[calc(1rem+env(safe-area-inset-bottom,0px))] sm:inset-x-auto sm:end-6 sm:bottom-6 sm:items-end sm:px-0 sm:pb-0";

export function FloatingSaveBarSlot({
  children,
  variant = "floating",
  idleFooter,
}: {
  children: ReactNode;
  variant?: "floating" | "docked";
  /** Shown in the docked footer while no editor has unsaved changes. */
  idleFooter?: ReactNode;
}) {
  const [slot, setSlot] = useState<HTMLElement | null>(null);
  const [activeCount, setActiveCount] = useState(0);
  const docked = variant === "docked";
  const floating = useCallback((node: HTMLElement | null) => {
    setSlot(node);
    const letGo = keepToastsAbove(node);
    return () => {
      setSlot(null);
      letGo?.();
    };
  }, []);

  const register = useCallback(() => {
    setActiveCount((n) => n + 1);
    return () => setActiveCount((n) => Math.max(0, n - 1));
  }, []);

  const ctx = useMemo<SlotContextValue>(
    () => ({ slot, docked, register }),
    [slot, docked, register],
  );

  return (
    <SlotContext.Provider value={ctx}>
      {children}
      {docked ? (
        <div className="border-border/60 bg-muted/20 shrink-0 border-t">
          <div ref={setSlot} className="divide-border/60 divide-y empty:hidden" />
          {activeCount === 0 && idleFooter}
        </div>
      ) : (
        <div ref={floating} className={STACK_CLASS} />
      )}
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
  const ctx = useContext(SlotContext);
  const register = ctx?.register;

  useEffect(() => register?.(), [register]);

  const actionLabel = saving
    ? (savingLabel ?? t("web.item.dialog.saving"))
    : (saveLabel ?? t("web.item.editMetadata.saveChanges"));

  const actionContent = saving ? (
    (savingLabel ?? t("web.item.dialog.saving"))
  ) : saveLabel ? (
    saveLabel
  ) : (
    <>
      <span className="sm:hidden">{t("web.item.editMetadata.saveBar.saveShort")}</span>
      <span className="max-sm:hidden">{t("web.item.editMetadata.saveChanges")}</span>
    </>
  );

  if (ctx?.docked && ctx.slot) {
    return createPortal(
      <div
        role="region"
        aria-label={t("web.item.editMetadata.saveBar.label", { title })}
        className="flex flex-wrap items-center justify-between gap-2 px-4 py-2.5 sm:gap-3 sm:px-6"
      >
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <span className="size-1.5 shrink-0 rounded-full bg-amber-500" aria-hidden />
          <span className="shrink-0 text-sm font-medium">
            {t("web.item.editMetadata.saveBar.title")}
          </span>
          <span
            dir="auto"
            className="bidi-text text-muted-foreground hidden min-w-0 truncate text-xs sm:inline"
          >
            {title}
          </span>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button variant="outline" size="sm" onClick={onDiscard} disabled={saving}>
            {t("web.shell.unsavedChanges.discard")}
          </Button>
          <Button size="sm" onClick={onSave} disabled={disabled} aria-label={actionLabel}>
            {actionContent}
          </Button>
        </div>
      </div>,
      ctx.slot,
    );
  }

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
        <div dir="auto" className="bidi-text text-muted-foreground truncate text-xs">
          {title}
        </div>
      </div>
      <Button variant="outline" size="sm" onClick={onDiscard} disabled={saving}>
        {t("web.shell.unsavedChanges.discard")}
      </Button>
      <Button size="sm" onClick={onSave} disabled={disabled} aria-label={actionLabel}>
        {actionContent}
      </Button>
    </div>
  );
  if (ctx?.slot) return createPortal(bar, ctx.slot);
  return (
    <div ref={keepToastsAbove} className={STACK_CLASS}>
      {bar}
    </div>
  );
}
