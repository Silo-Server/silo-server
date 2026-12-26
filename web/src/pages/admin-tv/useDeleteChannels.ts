import { useState } from "react";
import { toast } from "sonner";

import {
  deleteAdminTvChannel,
  deleteAdminTvChannels,
  isTvEditConflict,
  type AdminTvChannel,
  type AdminTvChannelSwitchFilter,
  type captureAdminTvAuthority,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";

import { explainRefusedSwitch } from "./live/turnOff";

/** Deleting what is chosen of the Channels list, and the question before it. */
export function useDeleteChannels({
  filter,
  matching,
  whole,
  chosen,
  authority,
  run,
  onStart,
  onError,
  onNotice,
  onKeep,
  onLetGo,
  onDone,
  recount,
}: {
  filter: AdminTvChannelSwitchFilter;
  /** Channels the filter keeps, as the list says it now. */
  matching: number;
  /** Everything the filter keeps is chosen as one. */
  whole: boolean;
  chosen: ReadonlyMap<string, AdminTvChannel>;
  authority: ReturnType<typeof captureAdminTvAuthority>;
  /** One bulk action at a time: the list's own. */
  run: (action: () => Promise<void>) => unknown;
  /** Clears what the page said of the action before. */
  onStart: () => void;
  onError: (text: string) => void;
  onNotice: (text: string) => void;
  /** These are still there, and stay chosen. */
  onKeep: (left: readonly AdminTvChannel[]) => void;
  /** The whole choice no longer holds. */
  onLetGo: () => void;
  onDone: () => void;
  /** Reads the list again, for how many the filter keeps now. */
  recount: () => Promise<number | undefined>;
}) {
  const t = useT();
  const invalidate = useInvalidateAdminTv();
  const [asking, setAsking] = useState(false);
  const [refusal, setRefusal] = useState<string | null>(null);

  /** Deletes all the filter keeps, on the server, only while that is the number shown. */
  const removeWhole = () =>
    run(async () => {
      onStart();
      setRefusal(null);
      try {
        const { matched, deleted, failed } = await deleteAdminTvChannels(
          filter,
          matching,
          authority,
        );
        setAsking(false);
        if (failed > 0) {
          const stopped = t("web.admin.tv.channels.bulk.deleteStopped", {
            done_text: formatCount(deleted),
            total_text: formatCount(matched),
            reason: t("web.admin.tv.common.actionFailed"),
          });
          onError(`${stopped} ${t("web.admin.tv.channels.bulk.deleteLeft")}`);
          return;
        }
        onDone();
        toast.success(
          t("web.admin.tv.channels.bulk.deleted", {
            count: deleted,
            count_text: formatCount(deleted),
          }),
        );
      } catch (err) {
        // Refused, nothing was deleted: the question stays, with the count as it is now.
        const refused = await explainRefusedSwitch(t, err, recount);
        if (refused && refused.left !== 0) {
          setRefusal(refused.text);
          return;
        }
        setAsking(false);
        onLetGo();
        if (refused) onNotice(t("web.admin.tv.live.switch.nothingLeft"));
        else onError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      } finally {
        void invalidate();
      }
    });

  /**
   * Deletes the channels chosen one by one, each at the version that was chosen.
   * It stops at the first refusal and says how far it got: the deleted rows
   * leave the list, the rest stay selected.
   */
  const removeChosen = () =>
    run(async () => {
      onStart();
      setRefusal(null);
      let removed = 0;
      // Delete only the versions the admin chose. A newer version may
      // contain a replacement schedule the admin has never seen.
      const targets = [...chosen.values()];
      try {
        for (const channel of targets) {
          await deleteAdminTvChannel({
            value: channel,
            etag: channel.etag,
            profileContext: authority,
          });
          removed++;
        }
        onDone();
        setAsking(false);
        toast.success(
          t("web.admin.tv.channels.bulk.deleted", {
            count: removed,
            count_text: formatCount(removed),
          }),
        );
      } catch (err) {
        // The version chosen is no longer the channel's: the same try would be
        // refused again, so that channel is let go, to be looked at first.
        const stale = isTvEditConflict(err) ? targets[removed] : undefined;
        const reason = stale
          ? t("web.admin.tv.channels.bulk.deleteChanged", { name: stale.name })
          : readableErrorText(err, t("web.admin.tv.common.actionFailed"));
        const stopped =
          removed === 0
            ? t("web.admin.tv.channels.bulk.deleteNone", { reason })
            : t("web.admin.tv.channels.bulk.deleteStopped", {
                done_text: formatCount(removed),
                total_text: formatCount(targets.length),
                reason,
              });
        // Keep the original validators for every channel still selected.
        const left = targets.slice(removed + (stale ? 1 : 0));
        const kept = left.length > 0 ? ` ${t("web.admin.tv.channels.bulk.deleteLeft")}` : "";
        onKeep(left);
        // Nothing deleted: the dialog still describes what Delete would do, so
        // the refusal is said there. After a partial delete its count is
        // wrong, so it closes and the page says what happened.
        if (removed === 0 && left.length > 0) setRefusal(stopped);
        else {
          setAsking(false);
          onError(stopped + kept);
        }
      } finally {
        void invalidate();
      }
    });

  return {
    asking,
    /** Why the last try was refused, said in the question. */
    refusal,
    ask: () => {
      setRefusal(null);
      setAsking(true);
    },
    close: () => setAsking(false),
    confirm: () => void (whole ? removeWhole() : removeChosen()),
  };
}
