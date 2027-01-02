import { X } from "lucide-react";
import "@/styles/live-tv.css";
import type { TVChannel, TVOnNowItem, TVProgram } from "@/api/v2/tv";
import { useServerNow } from "@/hooks/useServerNow";
import { useT } from "@/i18n";
import { PlayerModalDialog } from "@/player/components/PlayerModalDialog";
import { OVER_ARTWORK_BUTTON, panelOfOnNow } from "./panelData";
import { ProgramPanel } from "./ProgramPanel";

/**
 * The details of what a channel is playing, as the guide shows them, in the
 * place of the channel list: beside the picture, which plays on. It is a modal
 * dialog in the top layer, so it stays above a fullscreen player.
 */
export function PlayerProgramDetails({
  channel,
  program,
  listed,
  timeZone,
  onToggleFavorite,
  onClose,
}: {
  channel: TVChannel;
  /** What the player shows, which can be behind what the channel has on. */
  program: TVProgram;
  /** The programs the channel's own read lists, this one among them. */
  listed: readonly NonNullable<TVOnNowItem["now"]>[];
  timeZone: string;
  onToggleFavorite?: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const nowMs = useServerNow();
  const endMs = Date.parse(program.end_at);
  const panel = panelOfOnNow({
    channel,
    now: { program, summary: listed.find((slot) => slot.program.id === program.id)?.summary },
    upcoming: listed.filter((slot) => Date.parse(slot.program.start_at) >= endMs),
  });
  return (
    <PlayerModalDialog
      label={t("web.tv.detail.title")}
      onClose={onClose}
      className="tv-channel-tray bg-background text-foreground border-border max-h-none max-w-none overflow-hidden"
    >
      {/* Takes focus from a press on its text, so the player's keys stay the player's. */}
      <div tabIndex={-1} className="h-full overflow-y-auto overscroll-contain outline-none">
        {panel ? (
          <ProgramPanel
            panel={panel}
            nowMs={nowMs}
            timeZone={timeZone}
            watching
            onToggleFavorite={onToggleFavorite}
            className="pb-[env(safe-area-inset-bottom)]"
            close={
              <button
                type="button"
                data-autofocus
                className={OVER_ARTWORK_BUTTON}
                aria-label={t("web.ui.close")}
                title={t("web.ui.close")}
                onClick={onClose}
              >
                <X aria-hidden="true" className="size-4" />
              </button>
            }
          />
        ) : null}
      </div>
    </PlayerModalDialog>
  );
}
