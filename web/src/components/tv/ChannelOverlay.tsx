import { Pause, Play } from "lucide-react";
import { createPortal } from "react-dom";
import "@/styles/player-hud.css";
import type { TVChannel } from "@/api/v2/tv";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { ChannelActions } from "./ChannelBar";
import { FavoriteToggle } from "./FavoriteToggle";

interface ChannelOverlayProps {
  /** Shown and hidden with the player controls. */
  visible: boolean;
  channel: Pick<TVChannel, "id" | "name" | "number" | "favorite">;
  /** Marks or unmarks the channel as the profile's favorite. */
  onToggleFavorite?: () => void;
  onGuide?: () => void;
  /**
   * The browser would not start the picture without a press, as it does for a
   * channel address opened directly. The channel waits, and says how to start.
   */
  playBlocked?: boolean;
  playing: boolean;
  onPlayPause: () => void;
  dockToggleTarget?: HTMLElement | null;
  onChannelUp?: () => void;
  onChannelDown?: () => void;
  /** The channel switcher is open; it is drawn by the page, over everything. */
  listOpen: boolean;
  onListOpenChange: (open: boolean) => void;
}

/**
 * What a tuned channel adds over the picture: the star and ways to
 * browse or switch channels, in one bar at
 * the top beside the player's own Exit. What the channel shows is in the
 * bottom controls (ChannelHud). It is drawn inside the player so it stays with
 * it in fullscreen.
 */
export function ChannelOverlay({
  visible,
  channel,
  onToggleFavorite,
  onGuide,
  playBlocked = false,
  playing,
  onPlayPause,
  dockToggleTarget,
  onChannelUp,
  onChannelDown,
  listOpen,
  onListOpenChange,
}: ChannelOverlayProps) {
  const t = useT();
  const shown = visible || listOpen;
  const toggleLabel = playing ? t("web.player.controls.pause") : t("web.player.controls.play");

  return (
    <div className="hud hud-channel-overlay pointer-events-none absolute inset-0 z-20">
      {/* The dock sits outside the inert picture. The player continues to
          own pause and resume, including the live rewind window. */}
      {dockToggleTarget
        ? createPortal(
            <button
              type="button"
              className="hud-icon-btn"
              aria-label={toggleLabel}
              title={toggleLabel}
              onClick={onPlayPause}
            >
              {playing ? <Pause aria-hidden="true" /> : <Play aria-hidden="true" />}
            </button>,
            dockToggleTarget,
          )
        : null}
      {playBlocked ? (
        // Shown whether or not the controls are: nothing plays until it is pressed.
        <div className="absolute inset-0 flex items-center justify-center bg-black/40">
          <button
            type="button"
            autoFocus
            onClick={onPlayPause}
            className="hud-primary-btn pointer-events-auto min-h-14 gap-2.5 px-8 text-base"
          >
            <Play aria-hidden="true" className="size-5 fill-current" />
            {t("web.player.controls.play")}
          </button>
        </div>
      ) : null}
      <div
        // Hidden with the player's controls; `inert` takes it out of the tab
        // order and the accessibility tree while it is.
        inert={!shown}
        className={cn(
          "absolute end-[max(0.75rem,env(safe-area-inset-right))] top-[max(1rem,env(safe-area-inset-top))] z-50 transition-opacity duration-300 motion-reduce:transition-none sm:end-[max(2rem,env(safe-area-inset-right))] sm:top-[max(1.5rem,env(safe-area-inset-top))]",
          shown ? "opacity-100" : "opacity-0",
        )}
      >
        <div className="hud-card pointer-events-auto flex items-center gap-0.5 p-1 sm:gap-1">
          {onToggleFavorite ? (
            <FavoriteToggle
              channel={channel}
              onToggle={onToggleFavorite}
              className="hud-icon-btn"
            />
          ) : null}
          <ChannelActions
            onDown={onChannelDown}
            onUp={onChannelUp}
            onGuide={onGuide}
            listOpen={listOpen}
            onChannels={() => onListOpenChange(!listOpen)}
          />
        </div>
      </div>
    </div>
  );
}
