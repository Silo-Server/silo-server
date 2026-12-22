import { useId, useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { exactAmount, useT } from "@/i18n";
import { joinNames } from "@/lib/collections/nameList";
import {
  rowLibraryState,
  withLibraryIdChanges,
  type ChoiceLibrary,
  type LibraryIdChanges,
} from "@/lib/homeRows/libraryChoice";
import type { HomeRow } from "@/lib/homeRows/types";
import { useHomeRowTitle } from "@/lib/sectionTitle";
import { holdsCollections } from "@/lib/sectionTypes";
import { LibraryCheckChips } from "./LibraryCheckChips";

/**
 * "Libraries on Home": the libraries this profile leaves out of every Home
 * row. Before saving it names the shown rows that would have nothing left.
 */
export function HomeLibrariesDialog({
  libraries,
  excludedIds,
  rows,
  busy,
  onSave,
  onClose,
}: {
  libraries: readonly ChoiceLibrary[];
  excludedIds: readonly number[];
  /** Home's rows, whichever page the settings screen is on. */
  rows: readonly HomeRow[];
  busy: boolean;
  /**
   * Gets only what was ticked or unticked here. Calls `onFailed` when the save
   * fails, so it can be tried again.
   */
  onSave: (changes: LibraryIdChanges, onFailed: () => void) => void;
  onClose: () => void;
}) {
  const t = useT();
  const rowTitle = useHomeRowTitle();
  const helpId = useId();
  // Opened without a Radix trigger, so it hands focus back itself.
  const [opener] = useState(() => document.activeElement);
  // Only what was ticked here, over the setting as it is now: another tab may
  // change it while this is open.
  const [changes, setChanges] = useState<LibraryIdChanges>(new Map());
  const ids = withLibraryIdChanges(excludedIds, changes);
  // `busy` arrives a moment after a save starts, and a second click can beat
  // it. A save refused offline fails before `busy` ever shows.
  const saving = useRef(false);
  function save() {
    if (saving.current) return;
    saving.current = true;
    onSave(changes, () => {
      saving.current = false;
    });
  }
  const nothingLeft =
    libraries.length > 0 && libraries.every((library) => ids.includes(library.id));
  const gone = nothingLeft
    ? []
    : rows.filter((row) => {
        if (!row.shown || holdsCollections(row.sectionType)) return false;
        const state = rowLibraryState(row, libraries, ids);
        // A row whose libraries are gone for another reason isn't this setting's doing.
        return !state.showing && state.leftOutOfHome.length > 0;
      });
  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      <DialogContent
        className="sm:max-w-[640px]"
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          if (opener instanceof HTMLElement) opener.focus();
        }}
      >
        <DialogHeader>
          <DialogTitle>{t("web.home.preferences.librariesLabel")}</DialogTitle>
          <DialogDescription>{t("web.home.preferences.librariesDialogHelp")}</DialogDescription>
        </DialogHeader>
        <div className="grid grid-cols-[minmax(0,1fr)] gap-2.5">
          <LibraryCheckChips
            label={t("web.home.addRow.libraryChoice.leaveOutLabel")}
            describedBy={helpId}
            libraries={libraries}
            selectedIds={ids}
            leavesOut
            disabled={busy}
            onToggle={(id, on) => setChanges((current) => new Map(current).set(id, on))}
          />
          <p
            id={helpId}
            aria-live="polite"
            className={
              nothingLeft
                ? "text-destructive text-[0.8125rem] leading-relaxed"
                : "text-muted-foreground text-[0.8125rem] leading-relaxed"
            }
          >
            {nothingLeft
              ? t("web.home.preferences.librariesEmpty")
              : t("web.home.preferences.librariesDialogNote")}
          </p>
        </div>
        <div aria-live="polite" className="empty:hidden">
          {gone.length > 0 ? (
            <div className="border-border bg-accent/40 rounded-xl border p-3.5">
              <p className="text-sm font-semibold">
                {t("web.home.preferences.librariesRowsGone", { count: gone.length })}
              </p>
              <p className="text-muted-foreground mt-0.5 text-[0.8125rem] leading-relaxed">
                {t("web.home.preferences.librariesRowsGoneHelp", {
                  amount: exactAmount(gone.length),
                  rows: joinNames(gone.map((row) => rowTitle(row))),
                })}
              </p>
            </div>
          ) : null}
        </div>
        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button disabled={busy || nothingLeft} onClick={save}>
            {t("common.save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
