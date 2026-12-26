import { useState, type ReactNode } from "react";

import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useT } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { counted, heldText, type HeldRead } from "./liveText";

/** A held refresh of a source or a guide source, and since when it is held. */
export interface HeldState extends HeldRead {
  since: string;
}

/**
 * The held state for RefreshPanel, and the confirmation that applies the
 * next refresh anyway: it states what applying would do, and `apply` reads
 * the source again with force. A hold that clears while the confirmation is
 * open closes it. For a source, `removeAfterDays` says when the channels it
 * marks absent are removed: a forced refresh removes none itself.
 */
export function useHeldRefresh(
  held: HeldState | undefined,
  guide: boolean,
  apply: () => void,
  busy: boolean,
  removeAfterDays?: number,
): { panel?: { text: string; again: string; onApply: () => void }; dialog: ReactNode } {
  const t = useT();
  const [asking, setAsking] = useState(false);
  // A hold that ends (a refresh back within bounds) ends the question, so a
  // later hold does not open it unasked.
  if (!held && asking) setAsking(false);
  if (!held) return { dialog: null };
  const n = (value = 0) => counted(value).count_text;
  const panel = {
    text: heldText(t, held, guide),
    again: t("web.admin.tv.live.held.again", {
      since: formatDateTime(held.since, { dateStyle: "medium", seconds: false }),
    }),
    onApply: () => setAsking(true),
  };
  const rekeyed = !guide && held.code === "rekeyed";
  let title: string;
  let description: string;
  const expired = guide && held.code === "expired";
  if (expired) {
    title = t("web.admin.tv.live.held.guideExpiredConfirmTitle");
    description = t("web.admin.tv.live.held.guideExpiredConfirmBody");
  } else if (guide) {
    title = t("web.admin.tv.live.held.guideConfirmTitle");
    description = t("web.admin.tv.live.held.guideConfirmBody", {
      channels: n(held.to),
      programs: n(held.to_programs),
    });
  } else if (rekeyed) {
    title = t("web.admin.tv.live.held.rekeyedConfirmTitle");
    description = t("web.admin.tv.live.held.rekeyedConfirmBody", {
      absent: n(held.absent),
      added: n(held.new),
    });
  } else {
    title = t("web.admin.tv.live.held.sourceConfirmTitle");
    description = t("web.admin.tv.live.held.sourceConfirmBody", {
      absent: n(held.absent),
      from: n(held.from),
    });
    if (held.new) {
      description += " " + t("web.admin.tv.live.held.sourceConfirmNew", counted(held.new));
    }
  }
  if (!guide && removeAfterDays !== undefined) {
    description +=
      " " +
      (removeAfterDays === 0
        ? t("web.admin.tv.live.held.confirmRemovedNext")
        : t("web.admin.tv.live.held.confirmRemovedAfter", counted(removeAfterDays)));
  }
  const dialog = (
    <ConfirmDialog
      open={asking}
      onOpenChange={(open) => (busy ? undefined : setAsking(open))}
      title={title}
      description={description}
      confirmLabel={t("web.admin.tv.live.held.confirm")}
      variant={rekeyed || expired ? "destructive" : "default"}
      isPending={busy}
      className={TOUCH_TARGETS}
      onConfirm={() => {
        setAsking(false);
        apply();
      }}
    />
  );
  return { panel, dialog };
}
