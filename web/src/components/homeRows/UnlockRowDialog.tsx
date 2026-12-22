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
import type { ServerDifference } from "@/lib/homeRows/serverDifferences";
import type { HomeRow } from "@/lib/homeRows/types";
import { useHomeRowTitle } from "@/lib/sectionTitle";

/**
 * Settings > Home Screen: confirms giving up this profile's changes to a
 * locked row, and lists what that changes about it.
 */
export function UnlockRowDialog({
  row,
  differences,
  updatesOff,
  disabled,
  onConfirm,
  onClose,
  returnFocus,
}: {
  row: HomeRow;
  /** Null when the profile can't open what the server's row shows, so it may go away. */
  differences: ServerDifference[] | null;
  /** The profile's rows are frozen, so the row goes back to the frozen version. */
  updatesOff: boolean;
  disabled: boolean;
  onConfirm: () => void;
  onClose: () => void;
  /** The menu item that opened it is gone, so focus goes to the row's ⋯. */
  returnFocus: () => void;
}) {
  const t = useT();
  const rowTitle = useHomeRowTitle();
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        className="max-h-[calc(100dvh-2rem)] grid-rows-[auto_minmax(0,1fr)_auto]"
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          returnFocus();
        }}
      >
        <DialogHeader>
          <DialogTitle className="break-words">
            {t("web.home.rowLock.title", { row: rowTitle(row) })}
          </DialogTitle>
          <DialogDescription>
            {!differences
              ? t("web.home.rowLock.unknown")
              : updatesOff
                ? t("web.home.rowLock.descriptionOff")
                : t("web.home.rowLock.description")}
          </DialogDescription>
        </DialogHeader>
        {!differences ? null : differences.length > 0 ? (
          <dl
            // Focusable, so the keyboard can scroll a long list.
            tabIndex={0}
            className="divide-border border-border focus-visible:ring-ring/50 divide-y overflow-y-auto rounded-xl border text-sm outline-none focus-visible:ring-[3px]"
          >
            {differences.map(({ key, label, before, after }) => (
              <div
                key={key}
                className="grid gap-x-3 gap-y-0.5 px-3.5 py-2.5 sm:grid-cols-[8rem_minmax(0,1fr)]"
              >
                <dt className="text-muted-foreground">{label}</dt>
                <dd className="min-w-0 font-semibold break-words">
                  {before === undefined ? (
                    after
                  ) : (
                    <>
                      <span className="sr-only">
                        {t("web.home.rowLock.becomes", { before, after })}
                      </span>
                      <span aria-hidden>
                        <s className="text-muted-foreground me-2 font-normal">
                          <bdi>{before}</bdi>
                        </s>
                        <bdi>{after}</bdi>
                      </span>
                    </>
                  )}
                </dd>
              </div>
            ))}
          </dl>
        ) : (
          <p className="text-muted-foreground text-sm">{t("web.home.rowLock.nothingChanges")}</p>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button disabled={disabled} onClick={onConfirm}>
            {t("web.home.rowLock.confirm")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
