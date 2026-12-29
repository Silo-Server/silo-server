import { useCallback, useState } from "react";
import { useNavigate } from "react-router";
import { LeavePartyDialog } from "../LeavePartyDialog";
import { useOptionalAuth } from "@/hooks/useAuth";
import type { WatchPlaybackControllerValue } from "@/playback/watchPlaybackContext";
import { activeRecentRoom, type RecentRoom } from "./useRecentRooms";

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
  const [pending, setPending] = useState<Decision | null>(null);
  const ask = useCallback(
    (roomId: string | undefined, routed: boolean, play: () => void) => {
      const room =
        !roomId && userId != null && profileId ? activeRecentRoom(userId, profileId) : null;
      if (!room) {
        play();
        return;
      }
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
      <LeavePartyDialog
        room={current}
        onCancel={() => {
          setPending(null);
          if (pending.routed) navigate(-1);
        }}
        onPlay={() => {
          setPending(null);
          pending.play();
        }}
      />
    ) : null;
  return { startPlayback, syncRouteRequest, dialog };
}
