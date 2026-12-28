import { PartyOptions, type PartyOptionsProps } from "@/components/watchtogether/PartyOptions";
import { useState } from "react";
import {
  ConnectionStateLabel,
  ConnectionStatusDot,
  type WatchTogetherConnectionState,
} from "@/components/watchtogether/ConnectionStatusDot";
import { EndWatchPartyDialog } from "@/components/watchtogether/EndWatchPartyDialog";
import { useT } from "@/i18n";
import { useWatchTogetherInviteOrigins } from "@/hooks/useWatchTogetherInviteOrigins";
import {
  watchTogetherInviteAddresses,
  type GuestControlPolicy,
  type WatchTogetherRoomSnapshot,
} from "@/lib/watchTogether";

interface WatchTogetherPanelProps {
  room: WatchTogetherRoomSnapshot | null;
  sendRoomMessage?: PartyOptionsProps["sendRoomMessage"];
  connectionState: WatchTogetherConnectionState;
  visible: boolean;
  /** Gets the address the link should be on. */
  onCopyInvite: (origin: string | undefined) => void;
  onToggleGuestControl: (policy: GuestControlPolicy) => void;
  onEndRoom: () => void;
  onStopPlayback: () => void;
}

/**
 * A member's name in its own direction, the part of the row cut short; "(you)"
 * and the rest of the row keep the page's.
 */
function MemberName({ name }: { name: string }) {
  return (
    <span dir="auto" className="truncate">
      {name}
    </span>
  );
}

export function WatchTogetherPanel({
  room,
  connectionState,
  visible,
  onCopyInvite,
  onToggleGuestControl,
  sendRoomMessage,
  onEndRoom,
  onStopPlayback,
}: WatchTogetherPanelProps) {
  const t = useT();
  const [endConfirmOpen, setEndConfirmOpen] = useState(false);
  const [originsOpen, setOriginsOpen] = useState(false);
  const origins = useWatchTogetherInviteOrigins({ enabled: Boolean(room?.invite_path) });
  const choosesOrigin = Boolean(room?.invite_path) && origins.length > 1;
  const isHost = room?.self_can_manage_room === true;
  const policy = room?.guest_control_policy ?? "host_only";

  const policyLabel = isHost
    ? policy === "guest_play_pause"
      ? t("web.player.watchTogether.policy.guestsCanPause")
      : t("web.player.watchTogether.policy.hostOnly")
    : room?.self_can_control_transport
      ? t("web.player.watchTogether.policy.youCanPause")
      : t("web.player.watchTogether.policy.hostControls");

  return (
    <div
      aria-hidden={!visible}
      inert={!visible}
      className={`hud-party-panel absolute end-4 top-4 z-50 max-h-[calc(100%-2rem)] w-64 max-w-[calc(100%-2rem)] overflow-auto rounded-xl border border-white/10 bg-black/80 p-3 text-white shadow-2xl backdrop-blur-xl transition-opacity duration-300 ${
        visible ? "opacity-100" : "pointer-events-none opacity-0"
      }`}
    >
      {/* Label + status */}
      <div className="flex items-center gap-2 text-[0.625rem] font-semibold tracking-[0.16em] text-white/60 uppercase">
        <span>{t("web.player.watchTogether.title")}</span>
        <ConnectionStatusDot state={connectionState} className="size-1.5" />
        <span>
          <ConnectionStateLabel state={connectionState} />
        </span>
      </div>

      {/* Code + viewers */}
      <div className="mt-2 flex items-baseline gap-2">
        <span className="font-mono text-lg leading-none font-semibold tracking-wider">
          {room?.code ?? t("web.player.watchTogether.codePending")}
        </span>
        {room ? (
          <span className="text-xs text-white/50">
            {t("web.player.watchTogether.viewerCount", { count: room.member_count })}
          </span>
        ) : null}
      </div>

      {/* Policy */}
      {room && sendRoomMessage ? (
        <div className="mt-2 border-t border-white/15 pt-2 text-xs">
          <PartyOptions
            room={room}
            disabled={connectionState !== "connected"}
            sendRoomMessage={sendRoomMessage}
          />
        </div>
      ) : room ? (
        <div className="mt-1.5 text-[0.6875rem] leading-snug text-white/50">{policyLabel}</div>
      ) : (
        <div className="mt-1.5 text-[0.6875rem] leading-snug text-white/50">
          {t("web.player.watchTogether.syncingRoom")}
        </div>
      )}

      {room?.members?.length ? (
        <ul
          aria-label={t("web.player.watchTogether.viewersLabel")}
          className="mt-3 max-h-40 space-y-1.5 overflow-y-auto text-xs"
        >
          {room.members.map((member) => (
            <li
              key={`${member.user_id}:${member.profile_id}`}
              className="flex items-center justify-between gap-2"
            >
              <span className="flex overflow-hidden whitespace-pre">
                {member.is_self ? (
                  t("web.player.watchTogether.selfName", {
                    name: <MemberName name={member.display_name} />,
                  })
                ) : (
                  <MemberName name={member.display_name} />
                )}
              </span>
              {/* A long status ("Mise en mémoire tampon") is cut at half the row, so
                  the name and "(you)" always keep the other half. */}
              <span className="max-w-1/2 shrink-0 truncate text-white/60">
                {member.is_buffering
                  ? t("web.player.watchTogether.member.buffering")
                  : member.is_syncing
                    ? t("web.player.watchTogether.member.syncing")
                    : member.is_ready
                      ? t("web.player.watchTogether.member.ready")
                      : t("web.player.watchTogether.member.connected")}
              </span>
            </li>
          ))}
        </ul>
      ) : null}

      {/* Actions */}
      {isHost ? (
        <div className="mt-3 flex flex-wrap items-center gap-1 border-t border-white/8 pt-2.5">
          <button
            type="button"
            onClick={() =>
              choosesOrigin ? setOriginsOpen((open) => !open) : onCopyInvite(origins[0])
            }
            aria-expanded={choosesOrigin ? originsOpen : undefined}
            aria-label={t("web.player.watchTogether.copyInviteLabel")}
            className="rounded-md bg-white/12 px-2.5 py-1 text-[0.6875rem] font-medium text-white/90 transition-colors hover:bg-white/20"
          >
            {t("web.player.watchTogether.invite")}
          </button>
          {!sendRoomMessage ? (
            <button
              type="button"
              onClick={() =>
                onToggleGuestControl(
                  policy === "guest_play_pause" ? "host_only" : "guest_play_pause",
                )
              }
              className="rounded-md bg-white/12 px-2.5 py-1 text-[0.6875rem] font-medium text-white/90 transition-colors hover:bg-white/20"
            >
              {policy === "guest_play_pause"
                ? t("web.player.watchTogether.setHostOnly")
                : t("web.player.watchTogether.allowPause")}
            </button>
          ) : null}
          <button
            type="button"
            onClick={onStopPlayback}
            title={t("web.player.watchTogether.stopTitle")}
            className="ms-auto rounded-md bg-white/12 px-2.5 py-1 text-[0.6875rem] font-medium text-white/90 transition-colors hover:bg-white/20"
          >
            {t("web.player.watchTogether.stop")}
          </button>
          <button
            type="button"
            onClick={() => setEndConfirmOpen(true)}
            className="rounded-md bg-red-500/25 px-2.5 py-1 text-[0.6875rem] font-medium text-red-100 transition-colors hover:bg-red-500/35"
          >
            {t("web.player.watchTogether.end")}
          </button>
          {/* In the panel, not a menu: a menu opens on the page body, which
              fullscreen hides. */}
          {choosesOrigin && originsOpen ? (
            <ul
              aria-label={t("web.player.watchTogether.copyInviteLabel")}
              className="mt-1 w-full space-y-1"
            >
              {watchTogetherInviteAddresses(origins).map((address, index) => (
                <li key={address}>
                  <button
                    type="button"
                    dir="ltr"
                    onClick={() => {
                      setOriginsOpen(false);
                      onCopyInvite(origins[index]);
                    }}
                    className="w-full rounded-md bg-white/12 px-2.5 py-1.5 text-start text-xs break-all text-white/90 transition-colors hover:bg-white/20"
                  >
                    {address}
                  </button>
                </li>
              ))}
            </ul>
          ) : null}
        </div>
      ) : null}

      <EndWatchPartyDialog
        open={endConfirmOpen}
        onOpenChange={setEndConfirmOpen}
        onConfirm={() => {
          setEndConfirmOpen(false);
          onEndRoom();
        }}
      />
    </div>
  );
}
