import { useQuery } from "@tanstack/react-query";

import { captureAdminTvAuthority } from "@/api/v2/adminTv";
import {
  listAdminTvGuideSuggestions,
  type AdminTvGuideSuggestion,
  type AdminTvSourceChannel,
} from "@/api/v2/adminTvLive";
import type { MessageKey } from "@/i18n";

import { adminTvLiveKeys } from "./liveQueries";

type OfferReason = Exclude<AdminTvGuideSuggestion["reason"], "shared_guide_id">;

export const SUGGESTION_REASON: Record<OfferReason, MessageKey> = {
  guide_id: "web.admin.tv.live.suggest.reason.guideId",
  same_name: "web.admin.tv.live.suggest.reason.sameName",
  similar: "web.admin.tv.live.suggest.reason.similar",
};

/** A guide channel that can be picked for a channel: a suggestion, or one a search found. */
export type GuideOffer = {
  guideSourceId: string;
  key: string;
  label: string;
  reason?: OfferReason;
};

/**
 * The guide channels the server suggests for a channel, best first. One whose
 * guide id unrelated channels use too (`shared`) is shown and not offered.
 */
export function useGuideSuggestions(channel: AdminTvSourceChannel, enabled = true) {
  const query = useQuery({
    queryKey: adminTvLiveKeys.guideSuggestions(channel.channel_id),
    queryFn: ({ signal }) =>
      listAdminTvGuideSuggestions(channel.channel_id, captureAdminTvAuthority(), signal),
    enabled,
    staleTime: 30_000,
    retry: false,
  });
  const items = query.data?.items ?? [];
  return {
    isError: query.isError,
    isPending: query.isPending,
    partial: query.data?.partial ?? false,
    offers: items.flatMap((item): GuideOffer[] =>
      item.reason === "shared_guide_id"
        ? []
        : [
            {
              guideSourceId: item.guide_source_id,
              key: item.channel_key,
              label: item.display_names[0] ?? item.channel_key,
              reason: item.reason,
            },
          ],
    ),
    shared: items.filter((item) => item.reason === "shared_guide_id"),
  };
}
