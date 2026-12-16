import { useCallback, useRef, useState } from "react";
import { useNavigate } from "react-router";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import type { WatchPlaybackControllerValue } from "@/playback/watchPlaybackContext";
import { activeRecentRoom, leaveRecentRoom, type RecentRoom } from "./useRecentRooms";

type Starts = Pick<WatchPlaybackControllerValue, "startPlayback" | "syncRouteRequest">;
interface Decision {
  room: RecentRoom;
  routed: boolean;
  play: () => void;
}

/** Card buttons launch directly, while links launch when the watch route
 * mounts. Guard both before allocating a solo session or leaving the party. */
export function usePartyPlaybackGuard(starts: Starts) {
  const auth = useOptionalAuth();
  const userId = auth?.user?.id;
  const profileId = auth?.profile?.id;
  const navigate = useNavigate();
  const t = useT();
  const [pending, setPending] = useState<Decision | null>(null);
  const confirmed = useRef(false);
  const ask = useCallback(
    (roomId: string | undefined, routed: boolean, play: () => void) => {
      const room =
        !roomId && userId != null && profileId ? activeRecentRoom(userId, profileId) : null;
      if (!room) {
        play();
        return;
      }
      confirmed.current = false;
      setPending({ room, routed, play });
    },
    [userId, profileId],
  );
  const { startPlayback: start, syncRouteRequest: sync } = starts;
  const startPlayback = useCallback<Starts["startPlayback"]>(
    (request, trigger) => {
      if (trigger === "automatic") {
        start(request, trigger);
        return;
      }
      ask(request.roomId, false, () => start(request, trigger));
    },
    [ask, start],
  );
  const syncRouteRequest = useCallback<Starts["syncRouteRequest"]>(
    (request) => {
      ask(request.roomId, true, () => sync(request));
    },
    [ask, sync],
  );
  const current = pending?.room;
  const dialog =
    current && pending && current.user_id === userId && current.profile_id === profileId ? (
      <ConfirmDialog
        open
        title={t("web.player.room.leave")}
        description={
          current.phase === "playing"
            ? t("web.watchTogether.playing.guestNote")
            : [t("web.watchTogether.hub.codeLabel"), current.code, current.title]
                .filter(Boolean)
                .join(" · ")
        }
        confirmLabel={t("web.detail.actions.play")}
        onOpenChange={(open) => {
          if (open) return;
          setPending(null);
          if (pending.routed && !confirmed.current) navigate(-1);
        }}
        onConfirm={() => {
          const active = activeRecentRoom(current.user_id, current.profile_id, current);
          if (!active || active.token !== current.token || active.room_id !== current.room_id)
            return;
          confirmed.current = true;
          leaveRecentRoom(current);
          setPending(null);
          pending.play();
        }}
      />
    ) : null;
  return { startPlayback, syncRouteRequest, dialog };
}
