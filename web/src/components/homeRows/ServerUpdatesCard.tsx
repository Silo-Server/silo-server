import { useId } from "react";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Switch } from "@/components/ui/switch";
import type {
  PendingSectionPage,
  SectionUpdates,
} from "@/hooks/queries/homeRows/useSectionUpdates";
import { useT, type MessageKey } from "@/i18n";
import { useSectionTitle } from "@/lib/sectionTitle";
import { cn } from "@/lib/utils";
import { useReturnFocus } from "./useReturnFocus";

/**
 * Settings > Home Screen, above the pages: whether the server's rows and edits
 * keep reaching this profile. It covers every page at once.
 */
export function ServerUpdatesCard({ updates }: { updates: SectionUpdates }) {
  const t = useT();
  const id = useId();
  const { enabled, busy, failed } = updates;
  const off = enabled === false;
  const help = "text-muted-foreground col-start-1 row-start-1 text-[0.8125rem] leading-relaxed";
  return (
    <div
      className={cn(
        "surface-panel flex items-center gap-4 rounded-[22px] px-[22px] py-[18px] max-sm:items-start max-sm:p-4",
        off && "border-muted-foreground/50 border border-dashed",
      )}
    >
      <div className="min-w-0 flex-1 space-y-1">
        <label htmlFor={id} className="text-sm font-semibold">
          {t("web.home.updates.label")}
        </label>
        {/* Both texts take their room, so the page doesn't move when the state loads or changes. */}
        <div className="grid grid-cols-[minmax(0,1fr)]">
          <p id={enabled ? `${id}-help` : undefined} className={cn(help, !enabled && "invisible")}>
            {t("web.home.updates.onHelp")}
          </p>
          <p id={off ? `${id}-help` : undefined} className={cn(help, !off && "invisible")}>
            {t("web.home.updates.offHelp")}
          </p>
          {failed ? (
            <p role="alert" className={help}>
              {t("web.home.updates.loadFailed")}
            </p>
          ) : null}
        </div>
      </div>
      {failed ? (
        <Button size="sm" variant="outline" className="shrink-0" onClick={updates.reload}>
          {t("common.tryAgain")}
        </Button>
      ) : (
        <Switch
          id={id}
          aria-describedby={`${id}-help`}
          aria-busy={busy || undefined}
          // Not disabled while busy: that would drop keyboard focus.
          aria-disabled={busy || undefined}
          className={cn("max-sm:mt-0.5", enabled === undefined && "invisible")}
          checked={enabled ?? true}
          onCheckedChange={(next) => {
            if (!busy) updates.toggle(next === true);
          }}
        />
      )}
      {updates.confirming ? (
        <TurnOnDialog
          pages={updates.confirming}
          onConfirm={updates.confirm}
          onClose={updates.cancel}
        />
      ) : null}
    </div>
  );
}

const KINDS: ReadonlyArray<{ kind: "new" | "changed" | "removed"; label: MessageKey }> = [
  { kind: "new", label: "web.home.updates.new" },
  { kind: "changed", label: "web.home.updates.changed" },
  { kind: "removed", label: "web.home.updates.removed" },
];

function TurnOnDialog({
  pages,
  onConfirm,
  onClose,
}: {
  pages: PendingSectionPage[];
  onConfirm: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const sectionTitle = useSectionTitle();
  const returnFocus = useReturnFocus();
  const id = useId();
  const losesLocked = pages.some((page) => page.removed.some((row) => row.locked));
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        className="max-h-[calc(100dvh-2rem)] grid-rows-[auto_minmax(0,1fr)_auto_auto]"
        {...returnFocus}
      >
        <DialogHeader>
          <DialogTitle>{t("web.home.updates.dialogTitle")}</DialogTitle>
          <DialogDescription>{t("web.home.updates.dialogIntro")}</DialogDescription>
        </DialogHeader>
        <div
          // Focusable, so the keyboard can scroll a long list.
          tabIndex={0}
          role="group"
          aria-label={t("web.home.updates.dialogIntro")}
          className="border-border focus-visible:ring-ring/50 max-h-[22rem] overflow-y-auto rounded-xl border text-sm outline-none focus-visible:ring-[3px]"
        >
          {pages.map((page, index) => (
            <section
              key={`${page.scope}:${page.library_id ?? ""}`}
              aria-labelledby={`${id}-${index}`}
              className="border-border px-3.5 py-3 not-first:border-t"
            >
              <h3 id={`${id}-${index}`} className="font-semibold break-words">
                {page.scope === "home" ? t("web.home.rows.pages.home") : page.name}
              </h3>
              <dl className="mt-1.5 grid gap-x-3 gap-y-1.5 sm:grid-cols-[5.5rem_minmax(0,1fr)]">
                {KINDS.map(({ kind, label }) =>
                  page[kind].length > 0 ? (
                    <div key={kind} className="contents">
                      <dt className="text-muted-foreground">{t(label)}</dt>
                      <dd className="min-w-0">
                        <ul className="grid gap-1">
                          {page[kind].map((row) => (
                            <li
                              key={row.id}
                              dir="auto"
                              className={cn(
                                "break-words",
                                row.hidden ? "text-muted-foreground" : "font-medium",
                              )}
                            >
                              {row.hidden
                                ? t("web.home.updates.hiddenRow", { row: sectionTitle(row) })
                                : sectionTitle(row)}
                            </li>
                          ))}
                        </ul>
                      </dd>
                    </div>
                  ) : null,
                )}
              </dl>
            </section>
          ))}
        </div>
        <p className="text-muted-foreground text-sm">
          {losesLocked ? t("web.home.updates.dialogNoteRemoved") : t("web.home.updates.dialogNote")}
        </p>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {t("web.home.updates.keepOff")}
          </Button>
          <Button onClick={onConfirm}>{t("web.home.updates.turnOn")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
