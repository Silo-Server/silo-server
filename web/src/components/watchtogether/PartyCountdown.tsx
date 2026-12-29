import { useEffect, useState } from "react";
import { Play } from "lucide-react";
import { useT } from "@/i18n";
import type { WatchTogetherRoomConnectionResult } from "@/player/hooks/useWatchTogetherRoomConnection";
import type { PartyTransition } from "@/lib/watchTogether";

/** Display the shared clock. Only a room transport command can start the player. */
export function PartyCountdown({
  connection,
  transition,
  title,
  subtitle,
  starting = false,
  onExit,
  onChangeTitle,
}: {
  connection: WatchTogetherRoomConnectionResult;
  transition: PartyTransition;
  title: string;
  subtitle?: string;
  starting?: boolean;
  onExit: () => void;
  onChangeTitle: () => void;
}) {
  const t = useT();
  const [now, setNow] = useState(() => Date.now());
  const { room, sendRoomMessage, connectionState, serverTimeOffsetMs } = connection;
  const host = room?.self_can_manage_room === true;
  const connected = connectionState === "connected";
  const seconds = Math.ceil((Date.parse(transition.starts_at) - now - serverTimeOffsetMs) / 1000);
  const action = (action: "cancel" | "play_now") =>
    sendRoomMessage({ type: "advance_action", transition_id: transition.transition_id, action });
  useEffect(() => {
    const update = () => setNow(Date.now());
    const id = window.setInterval(update, 200);
    document.addEventListener("visibilitychange", update);
    return () => {
      window.clearInterval(id);
      document.removeEventListener("visibilitychange", update);
    };
  }, []);
  return (
    <section
      aria-label={t("watchParty.next.title")}
      className="hud fixed inset-0 z-[80] flex flex-col justify-center gap-6 overflow-y-auto bg-linear-to-br from-slate-950 via-black to-emerald-950 px-[8vw] py-6 text-white"
    >
      <div className="flex flex-col gap-2">
        <span className="text-xs font-semibold tracking-[0.16em] text-white/65 uppercase">
          {t("watchParty.next.title")}
        </span>
        <h2 className="text-3xl font-bold tracking-tight text-balance sm:text-5xl" dir="auto">
          {title}
        </h2>
        {subtitle ? (
          <p className="text-base font-medium text-white/75 sm:text-xl" dir="auto">
            {subtitle}
          </p>
        ) : null}
      </div>
      <div className="flex max-w-lg flex-col gap-2">
        <div className="flex flex-wrap items-baseline justify-between gap-2 font-medium tabular-nums">
          <span role="status" className="empty:sr-only">
            {!connected
              ? t("web.watchTogether.connection.connecting")
              : starting
                ? t("watchParty.next.starting")
                : seconds <= 0
                  ? t("watchParty.next.preparing")
                  : null}
          </span>
          {connected && !starting && seconds > 0 ? (
            <span role="timer">{t("watchParty.next.countdown", { seconds })}</span>
          ) : null}
          <span className="text-sm text-white/70">
            {t("watchParty.next.ready", {
              ready: transition.ready_count,
              total: transition.participant_count,
            })}
          </span>
        </div>
        <div
          aria-hidden
          className="h-1 overflow-hidden rounded-full bg-white/20 forced-colors:bg-[Canvas] forced-colors:outline forced-colors:outline-[CanvasText]"
        >
          <div
            className="h-full rounded-full bg-emerald-300 motion-safe:transition-all forced-colors:bg-[Highlight]"
            style={{
              width:
                Math.min(
                  100,
                  Math.max(
                    0,
                    (100 * transition.ready_count) / Math.max(1, transition.participant_count),
                  ),
                ) + "%",
            }}
          />
        </div>
      </div>
      {host ? (
        <div className="flex flex-wrap gap-3">
          <button
            type="button"
            className="hud-primary-btn flex min-h-11 items-center justify-center gap-2 px-5"
            disabled={!connected || starting || seconds <= 0}
            onClick={() => action("play_now")}
          >
            <Play aria-hidden className="size-4 fill-current" />
            {t("watchParty.next.playNow")}
          </button>
          <button
            type="button"
            className="hud-secondary-btn min-h-11 px-5"
            disabled={!connected}
            onClick={() => action("cancel")}
          >
            {starting ? t("web.watchTogether.playing.stop") : t("watchParty.next.cancel")}
          </button>
          <button
            type="button"
            className="hud-secondary-btn min-h-11 px-5"
            disabled={!connected}
            onClick={() => {
              if (action("cancel").ok) onChangeTitle();
            }}
          >
            {t("web.watchTogether.room.changeUpNext")}
          </button>
        </div>
      ) : null}
      {!host || !connected ? (
        <button
          type="button"
          className="hud-secondary-btn min-h-11 self-start px-5"
          onClick={onExit}
        >
          {t("player.goBack")}
        </button>
      ) : null}
    </section>
  );
}
