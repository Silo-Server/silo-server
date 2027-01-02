import { ConfirmDialog } from "@/components/ConfirmDialog";
import { numberText, useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { counted } from "./liveText";

/**
 * What a source save asks about before it goes ahead: numbering `count`
 * channels again from `start`, or a lower removal window of `days` that
 * makes `count` channels the source no longer lists due.
 */
export type SaveQuestion =
  | { kind: "renumber"; count: number; start: number }
  | { kind: "lower"; count: number; days: number };

/** What the admin has already agreed to when the save runs again. */
export interface SaveConfirmed {
  renumber?: boolean;
  lower?: boolean;
}

/**
 * Asks `question`. Confirming hands back what the admin agreed to, so the
 * save runs again without asking it twice.
 */
export function SaveConfirm({
  question,
  busy,
  onClose,
  onConfirm,
}: {
  question: SaveQuestion | null;
  busy: boolean;
  onClose: () => void;
  onConfirm: (confirmed: SaveConfirmed) => void;
}) {
  const t = useT();
  const renumber = question?.kind === "renumber";
  return (
    <ConfirmDialog
      open={question !== null}
      onOpenChange={(open) => (open || busy ? undefined : onClose())}
      title={t(
        renumber
          ? "web.admin.tv.live.numbers.confirmTitle"
          : "web.admin.tv.live.lower.confirmTitle",
      )}
      description={
        question === null
          ? ""
          : question.kind === "renumber"
            ? t("web.admin.tv.live.numbers.confirmBody", {
                ...counted(question.count),
                start: numberText(question.start),
              })
            : t(
                question.days === 0
                  ? "web.admin.tv.live.lower.confirmBodyZero"
                  : "web.admin.tv.live.lower.confirmBody",
                counted(question.count),
              )
      }
      confirmLabel={t(
        renumber ? "web.admin.tv.live.numbers.confirm" : "web.admin.tv.live.lower.confirm",
      )}
      variant={renumber ? undefined : "destructive"}
      isPending={busy}
      className={TOUCH_TARGETS}
      onConfirm={() => onConfirm(renumber ? { renumber: true } : { renumber: true, lower: true })}
    />
  );
}
