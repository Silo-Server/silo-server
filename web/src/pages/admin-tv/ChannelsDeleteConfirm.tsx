import type { RefObject } from "react";

import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import type { useDeleteChannels } from "./useDeleteChannels";

/** Asks before what is chosen of the Channels list is deleted. */
export function ChannelsDeleteConfirm({
  count,
  elsewhere,
  whole,
  settled,
  working,
  running,
  deleting,
}: {
  count: number;
  /** Of those, how many are on other pages. */
  elsewhere: number;
  whole: boolean;
  /** The list on screen is the one that was asked for. */
  settled: boolean;
  working: boolean;
  /** Whether a bulk action runs, as of now. */
  running: RefObject<boolean>;
  deleting: ReturnType<typeof useDeleteChannels>;
}) {
  const t = useT();
  return (
    <ConfirmDialog
      open={deleting.asking}
      onOpenChange={(open) => {
        // Confirming keeps the dialog open while the deletes run, with its
        // button off, so the same channels cannot be sent twice.
        if (running.current) return;
        if (!open) deleting.close();
      }}
      title={t("web.admin.tv.channels.bulk.deleteTitle", {
        count: count,
        count_text: formatCount(count),
      })}
      description={t("web.admin.tv.channels.bulk.deleteDescription", { count: count })}
      bullets={
        elsewhere > 0
          ? {
              label: t("web.admin.tv.channels.bulk.label"),
              items: [
                t("web.admin.tv.channels.bulk.selectedElsewhere", {
                  count: elsewhere,
                  count_text: formatCount(elsewhere),
                }),
              ],
            }
          : undefined
      }
      confirmLabel={t("web.admin.tv.channels.bulk.delete")}
      variant="destructive"
      irreversible
      isPending={working}
      // Its count is the promise: none is made while it is read again.
      confirmDisabled={whole && !settled}
      error={deleting.refusal}
      className={TOUCH_TARGETS}
      onConfirm={deleting.confirm}
    />
  );
}
