import { useRef } from "react";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useT } from "@/i18n";
import { activeRecentRoom, leaveRecentRoom, type RecentRoom } from "./hooks/useRecentRooms";

export function LeavePartyDialog({
  room: current,
  onCancel,
  onPlay,
}: {
  room: RecentRoom;
  onCancel: () => void;
  onPlay: () => void;
}) {
  const t = useT();
  const confirmed = useRef(false);
  return (
    <ConfirmDialog
      open
      title={t("web.player.room.leave")}
      description={
        current.phase === "playing"
          ? current.role === "host"
            ? t("web.watchTogether.room.hostFooter")
            : t("web.watchTogether.playing.guestNote")
          : [t("web.watchTogether.hub.codeLabel"), current.code, current.title]
              .filter(Boolean)
              .join(" · ")
      }
      confirmLabel={t("watchParty.soloGuard.confirm")}
      onOpenChange={(open) => {
        if (open) return;
        if (!confirmed.current) onCancel();
      }}
      onConfirm={() => {
        const active = activeRecentRoom(current.user_id, current.profile_id, current);
        if (!active || active.token !== current.token || active.room_id !== current.room_id) return;
        confirmed.current = true;
        leaveRecentRoom(current);
        onPlay();
      }}
    />
  );
}
