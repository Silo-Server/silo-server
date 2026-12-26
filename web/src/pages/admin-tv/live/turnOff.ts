import { useQueryClient } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { tvSwitchRefusal } from "@/api/v2/adminTv";
import type { MessageKey, Translate } from "@/i18n";

import { liveStreamsQuery, useLiveChannelsOn } from "./liveQueries";
import { isNotInBuild } from "./liveText";

/** Up to this many channels picked by hand are turned off without a question, while nobody watches one. */
const PICKED_FREELY = 10;
const ASK_AFTER_MS = 2_000;

/**
 * Whether turning channels off is asked about first. It goes by what is
 * turned off, however it was selected: everything a list keeps, more than a
 * handful, or a channel someone is watching. Who is watching is read at that
 * moment; when it cannot be, the question is asked, and says so.
 */
export function useAsksBeforeOff() {
  const queryClient = useQueryClient();
  const live = useLiveChannelsOn();
  return async (ids: readonly string[], everything: boolean): Promise<boolean> => {
    if (ids.length > PICKED_FREELY || (everything && ids.length > 1)) return true;
    if (live === false) return false;
    try {
      // A server slow to answer is not waited for: the question says it is still checking.
      const streams = await Promise.race([
        queryClient.fetchQuery({
          ...liveStreamsQuery(captureProfileRequestContext()),
          staleTime: 0,
        }),
        new Promise<undefined>((resolve) => setTimeout(resolve, ASK_AFTER_MS)),
      ]);
      return (
        !streams ||
        streams.viewers.some(
          (viewer) => viewer.state !== "ended" && ids.includes(viewer.channel_id),
        )
      );
    } catch (error) {
      return !isNotInBuild(error);
    }
  };
}

const REFUSED_TEXT: Record<NonNullable<ReturnType<typeof tvSwitchRefusal>>, MessageKey> = {
  count_changed: "web.admin.tv.live.switch.countChanged",
  switch_running: "web.admin.tv.live.switch.running",
};

/**
 * Why the server refused to switch a whole selection, in words, and how many
 * channels the selection holds now, counted again; undefined for any other
 * failure. Nothing was switched.
 */
export async function explainRefusedSwitch(
  t: Translate,
  error: unknown,
  recount: () => Promise<number | undefined>,
): Promise<{ text: string; left: number | undefined } | undefined> {
  const refusal = tvSwitchRefusal(error);
  return refusal && { left: await recount(), text: t(REFUSED_TEXT[refusal]) };
}
