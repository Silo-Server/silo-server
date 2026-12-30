import { useId, type ReactNode } from "react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { useT } from "@/i18n";

interface ConfirmDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description: ReactNode;
  confirmLabel?: string;
  alternativeAction?: ReactNode;
  /** Label for the dismiss button; change it when "Cancel" would read as the action. */
  cancelLabel?: string;
  variant?: "default" | "destructive";
  onConfirm: (event: React.MouseEvent<HTMLButtonElement>) => void;
  isPending?: boolean;
  /** Turns the confirm button off without a spinner, e.g. while `error` explains why. */
  confirmDisabled?: boolean;
  /** What the action does, one line each, under the description. */
  bullets?: { label: string; items: string[] };
  /** Says "This can't be undone." beside the buttons. */
  irreversible?: boolean;
  /** Where focus goes on close, when the control that opened it is gone (e.g. a menu item). */
  onCloseAutoFocus?: (event: Event) => void;
  /** Why the action didn't happen, shown in the dialog; the caller keeps it open. */
  error?: string | null;
  /** Extra classes for the dialog's content, e.g. a page's touch-target sizing. */
  className?: string;
}

export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  description,
  confirmLabel,
  alternativeAction,
  cancelLabel,
  variant = "default",
  onConfirm,
  isPending,
  confirmDisabled,
  bullets,
  irreversible = false,
  onCloseAutoFocus,
  error,
  className,
}: ConfirmDialogProps) {
  const t = useT();
  const confirmText = confirmLabel ?? t("web.shell.confirmDialog.confirm");
  const id = useId();
  const items = bullets?.items ?? [];
  const itemId = (index: number) => `${id}-item-${index}`;
  const descriptionId = `${id}-description`;
  const noteId = `${id}-note`;
  // The list and the warning sit outside the description, so name them too:
  // a screen reader then reads every consequence when the dialog opens.
  const describedBy = [
    descriptionId,
    ...items.map((_, index) => itemId(index)),
    ...(irreversible ? [noteId] : []),
  ].join(" ");
  const buttons = (
    <>
      <AlertDialogCancel>{cancelLabel ?? t("common.cancel")}</AlertDialogCancel>
      {alternativeAction}
      <AlertDialogAction
        onClick={onConfirm}
        variant={variant === "destructive" ? "destructive" : "default"}
        disabled={isPending || confirmDisabled}
      >
        {isPending ? (
          <>
            <span className="me-2 inline-block h-3 w-3 shrink-0 animate-spin rounded-full border-2 border-current border-t-transparent" />
            {confirmText}
          </>
        ) : (
          confirmText
        )}
      </AlertDialogAction>
    </>
  );
  return (
    <AlertDialog open={open} onOpenChange={onOpenChange}>
      <AlertDialogContent
        aria-describedby={describedBy}
        onCloseAutoFocus={onCloseAutoFocus}
        className={className}
      >
        <AlertDialogHeader>
          <AlertDialogTitle>{title}</AlertDialogTitle>
          <AlertDialogDescription>
            <span id={descriptionId}>{description}</span>
          </AlertDialogDescription>
        </AlertDialogHeader>
        {items.length > 0 ? (
          <ul aria-label={bullets?.label} className="m-0 grid list-disc gap-1 ps-5 text-sm">
            {items.map((item, index) => (
              <li key={`${item}-${index}`} id={itemId(index)}>
                {item}
              </li>
            ))}
          </ul>
        ) : null}
        {error ? (
          <p role="alert" className="text-destructive text-sm font-medium">
            {error}
          </p>
        ) : null}
        {irreversible ? (
          <AlertDialogFooter className="items-center sm:justify-between">
            <p id={noteId} className="text-muted-foreground text-sm sm:grow sm:basis-32">
              {t("web.shell.confirmDialog.irreversible")}
            </p>
            {/* Below sm the buttons stack at full width, as in the default footer,
                so a long label can't push one past the dialog's edge. From sm up
                they sit at the end beside the note, which keeps at least 8rem:
                with less room the buttons move below it instead of squeezing it,
                and wrap onto a second line when they don't fit side by side. */}
            <div className="flex w-full flex-col-reverse gap-2 sm:ms-auto sm:w-auto sm:flex-row sm:flex-wrap sm:justify-end">
              {buttons}
            </div>
          </AlertDialogFooter>
        ) : (
          <AlertDialogFooter>{buttons}</AlertDialogFooter>
        )}
      </AlertDialogContent>
    </AlertDialog>
  );
}
