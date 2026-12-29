import { useState } from "react";
import { toast } from "sonner";

import {
  getAdminTvChannel,
  tvFieldErrors,
  type AdminTvChannel,
  type AdminTvWarning,
  type Guarded,
} from "@/api/v2/adminTv";
import type { AdminAuthority } from "@/api/v2/adminAuthority";
import { useT } from "@/i18n";

import {
  ChannelSaveError,
  saveChannel,
  type ChannelSavePlan,
  type ChannelSaveStep,
} from "./channelSave";
import { tvCreateErrorText } from "./tvText";
import { useGuardedEditor } from "./useGuardedEditor";

/**
 * A channel being edited, for the scheduled and the live channel's page:
 * `useGuardedEditor` with the writes of one save (see `saveChannel`). Each
 * write that lands is the page's record from then on, so after a refusal only
 * the rest is unsaved.
 */
export function useChannelEditor<Unsaved extends null = never>(
  /** The channel. With `Unsaved` null, none yet: the first save creates it. */
  initial: Guarded<AdminTvChannel> | NoInfer<Unsaved>,
) {
  const t = useT();
  const { runSave, reload, ...guarded } = useGuardedEditor<AdminTvChannel, Unsaved>(
    initial,
    (current) => getAdminTvChannel(current.value.id, current.profileContext),
  );
  // The image that was removed when the read for the next validator failed.
  const [unread, setUnread] = useState<ChannelSaveStep | null>(null);

  /** Resolves the channel once every write of the plan landed. */
  async function save(
    plan: ChannelSavePlan,
    authority: AdminAuthority,
    onLanded: (
      channel: Guarded<AdminTvChannel>,
      step: ChannelSaveStep,
      warnings: AdminTvWarning[],
    ) => void,
  ) {
    let saved: Guarded<AdminTvChannel> | undefined;
    await runSave(
      async (start) => {
        try {
          saved = await saveChannel(start, plan, authority, (landed, step, warnings) => {
            guarded.adopt(landed);
            onLanded(landed, step, warnings);
          });
          return saved;
        } catch (err) {
          if (!(err instanceof ChannelSaveError)) throw err;
          if (!err.unread) throw err.cause;
          // The image is gone; only the read for the next validator failed.
          setUnread(err.step);
          guarded.markConflict();
          // The notice says it of an on-screen image, whose removal leaves the logo.
          if (err.step === "logo") toast.success(t("web.admin.tv.channels.logo.removed"));
        }
      },
      plan.create
        ? (err) => tvFieldErrors(err).name ?? tvCreateErrorText(t, err, "channel")
        : undefined,
    );
    return saved;
  }

  return {
    ...guarded,
    save,
    /** After a conflict: the latest record, for the page to carry its inputs over to. */
    reload: async () => {
      const moved = await reload();
      if (moved) setUnread(null);
      return moved;
    },
    conflictText: t(
      unread === "screenLogo"
        ? "web.admin.tv.conflict.screenLogoRemoved"
        : unread
          ? "web.admin.tv.conflict.logoRemoved"
          : "web.admin.tv.conflict.channel",
    ),
  };
}
