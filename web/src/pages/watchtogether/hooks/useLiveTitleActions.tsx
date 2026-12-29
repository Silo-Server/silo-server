import {
  captureSuggestionDraft,
  createRoomSuggestion,
} from "@/api/v2/watchTogetherSuggestionCreate";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { stageRoomItem } from "@/api/v2/watchTogetherStage";
import { selectRoomItem } from "@/api/v2/watchTogetherSelection";
import { useCallback, useState } from "react";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { useT } from "@/i18n";
import { episodeName } from "@/lib/episodeCardLabels";
import type { LiveRoomPresence } from "./useLiveRoomPresence";
import type { StartPartyTarget } from "../StartPartySheet";

export interface PartyTitle extends StartPartyTarget {
  content_type: "movie" | "episode";
}

/** Detail pages and card menus share the same suggestion and replacement rules. */
export function useLiveTitleActions(live: LiveRoomPresence | null) {
  const t = useT();
  const [replacement, setReplacement] = useState<{ roomId: string; target: PartyTitle } | null>(
    null,
  );
  const navigate = useViewTransitionNavigate();

  const suggest = useCallback(
    async (target: PartyTitle) => {
      if (!live) return;
      const draft = captureSuggestionDraft(live.room_id, live.token, {
        content_id: target.content_id,
        content_type: target.content_type,
        title: target.title,
        subtitle: target.subtitle ?? "",
        poster_url: target.poster_url ?? "",
      });
      try {
        await createRoomSuggestion(draft);
        if (draft.authority && isCapturedProfileAuthorityActive(draft.authority)) {
          toast.success(t("web.watchTogether.detail.suggestedTo", { code: live.code }), {
            action: {
              label: t("web.watchTogether.detail.openRoom"),
              onClick: () =>
                navigate(`/rooms/${live.room_id}?room_token=${encodeURIComponent(live.token)}`),
            },
          });
        }
      } catch (error) {
        if (error instanceof StaleApiRequestContextError) return;
        toast.error(
          error instanceof Error ? error.message : t("web.watchTogether.common.suggestFailed"),
        );
      }
    },
    [live, navigate, t],
  );

  const select = useCallback(
    async (target: PartyTitle) => {
      if (!live || live.role !== "host" || live.selection_mode !== "host_pick") return;
      const authority = captureProfileRequestContext();
      try {
        const apply = live.phase === "lobby" ? stageRoomItem : selectRoomItem;
        await apply(
          live.room_id,
          { content_id: target.content_id, library_id: target.library_id },
          authority,
        );
        if (authority && isCapturedProfileAuthorityActive(authority)) {
          navigate(`/rooms/${live.room_id}?room_token=${encodeURIComponent(live.token)}`);
        }
      } catch (error) {
        if (error instanceof StaleApiRequestContextError) return;
        toast.error(
          error instanceof Error
            ? error.message
            : t("web.watchTogether.detail.playFailed", { code: live.code }),
        );
      }
    },
    [live, navigate, t],
  );

  const choose = useCallback(
    (target: PartyTitle) => {
      if (!live || live.role !== "host" || live.selection_mode !== "host_pick") return;
      if (live.phase === "lobby") void select(target);
      else setReplacement({ roomId: live.room_id, target });
    },
    [live, select],
  );
  const confirmation =
    live &&
    replacement &&
    live.room_id === replacement.roomId &&
    live.phase === "playing" &&
    live.role === "host" &&
    live.selection_mode === "host_pick" ? (
      <ConfirmDialog
        open
        onOpenChange={(open) => {
          if (!open) setReplacement(null);
        }}
        title={t("web.detail.actions.playInRoom", { code: live.code })}
        description={t("web.watchTogether.playing.hostNote")}
        confirmLabel={t("web.watchTogether.voting.playForEveryone", {
          title: episodeName(t, replacement.target.episode_number, replacement.target.title),
        })}
        onConfirm={() => void select(replacement.target)}
      />
    ) : null;
  return { choose, suggest, confirmation };
}
