import { useRef, useState } from "react";
import {
  Captions,
  CaptionsOff,
  Check,
  Maximize,
  Minimize,
  Pause,
  Play,
  Volume2,
  VolumeX,
} from "lucide-react";

import { useT, type Translate } from "@/i18n";
import type { LiveTimelineView } from "@/lib/tv/liveTimeline";
import { cn } from "@/lib/utils";
import { SkipGlyph } from "@/player/components/PlayerControlsParts";
import { PlayerMenuSurface } from "@/player/components/PlayerMenuSurface";
import { VolumeControl } from "@/player/components/VolumeControl";
import { useCoarsePointer } from "@/player/hooks/useCoarsePointer";

import { LiveButton } from "./LiveButton";
import { LiveTimeline } from "./LiveTimeline";
import type { useLiveCaptions } from "./useLiveCaptions";
import type { LiveVolume } from "./useLiveVolume";
import { behindClock } from "./liveTimelineText";

type LiveCaptions = ReturnType<typeof useLiveCaptions>;

/**
 * The controls of a live channel: the timeline with the way back to live at
 * its live end, and under it play, the two skips, sound, captions and
 * fullscreen. The lower row is six 44 px buttons at most, which fit a phone
 * 320 px wide.
 *
 * A control that has nothing to do just now is dimmed, not removed, so the
 * row does not move about as the viewer goes back and comes forward again.
 */
export function LiveControls({
  view,
  paused,
  onTogglePlay,
  skipSeconds,
  onSkipBack,
  onSkipForward,
  onSeekBehind,
  onGoLive,
  isBehindCushion,
  onDraggingChange,
  sound,
  captions,
  fullscreen,
  onToggleFullscreen,
}: {
  view: LiveTimelineView;
  paused: boolean;
  onTogglePlay: () => void;
  /** The profile's skip steps, the same as the library player's. */
  skipSeconds: { back: number; forward: number };
  onSkipBack: () => void;
  onSkipForward: () => void;
  onSeekBehind: (seconds: number) => void;
  onGoLive: () => void;
  /** After a stall the picture follows live from further back than it has to. */
  isBehindCushion: boolean;
  onDraggingChange?: (dragging: boolean) => void;
  /** The level and mute, shared with the library player. */
  sound: LiveVolume;
  /** The stream has captions and a track for them. */
  captions: LiveCaptions | null;
  fullscreen: boolean;
  onToggleFullscreen: () => void;
}) {
  const t = useT();
  const playLabel = paused ? t("web.player.controls.play") : t("web.player.controls.pause");
  // A finger has the device's own volume buttons, as in the library player: a mute button, no slider.
  const touch = useCoarsePointer();
  const silent = sound.muted || sound.volume === 0;
  const muteLabel = silent ? t("web.tv.live.unmute") : t("web.tv.live.mute");
  const fullscreenLabel = fullscreen
    ? t("web.player.controls.exitFullscreen")
    : t("web.player.controls.fullscreen");
  const backLabel = t("web.player.controls.skipBack", { count: skipSeconds.back });
  const forwardLabel = t("web.player.controls.skipForward", { count: skipSeconds.forward });

  return (
    <div className="mt-2">
      {/* Time runs left to right in every language, as on the library player: live is on the right. */}
      <div dir="ltr" className="flex items-center gap-2">
        <div className="min-w-0 flex-1">
          <LiveTimeline
            view={view}
            onSeekBehind={onSeekBehind}
            onGoLive={onGoLive}
            onDraggingChange={onDraggingChange}
          />
        </div>
        {view.seekable ? (
          // Its width is kept at live too, so the bar is one length throughout.
          <span
            aria-hidden="true"
            data-testid="live-behind"
            className={cn(
              // On a phone the bar needs the room: the button beside it and the bar's own bubble say it.
              "min-w-[3.25rem] text-end text-[0.8125rem] font-semibold text-[var(--hud-paper)] tabular-nums max-sm:hidden",
              // Under a second behind is the live point itself: no "−0:00".
              (view.atLive || view.behind < 1) && "invisible",
            )}
          >
            {behindClock(view.behind)}
          </span>
        ) : null}
        <LiveButton atLive={view.atLive} canGoCloser={isBehindCushion} onGoLive={onGoLive} />
      </div>
      <div className="flex items-center gap-1 sm:gap-1.5">
        {/* Back is on the left and forward on the right in every language, as time runs on the bar. */}
        <div dir="ltr" className="flex items-center gap-1 sm:gap-1.5">
          <button
            type="button"
            className="hud-icon-btn"
            onClick={onTogglePlay}
            aria-label={playLabel}
            title={playLabel}
          >
            {paused ? <Play aria-hidden="true" /> : <Pause aria-hidden="true" />}
          </button>
          <button
            type="button"
            className="hud-icon-btn"
            onClick={view.canBack ? onSkipBack : undefined}
            aria-disabled={!view.canBack}
            aria-label={backLabel}
            title={backLabel}
          >
            <SkipGlyph direction="back" seconds={skipSeconds.back} />
          </button>
          <button
            type="button"
            className="hud-icon-btn"
            onClick={view.canForward ? onSkipForward : undefined}
            aria-disabled={!view.canForward}
            aria-label={forwardLabel}
            title={forwardLabel}
          >
            <SkipGlyph direction="forward" seconds={skipSeconds.forward} />
          </button>
        </div>
        {touch ? (
          <button
            type="button"
            className="hud-icon-btn ms-auto"
            onClick={sound.toggleMute}
            aria-label={muteLabel}
            title={muteLabel}
          >
            {silent ? <VolumeX aria-hidden="true" /> : <Volume2 aria-hidden="true" />}
          </button>
        ) : (
          // The library player's own control. Where the row is too narrow for
          // the slider, the button, the arrow keys and the wheel still work.
          <div className="ms-auto max-[480px]:[&_[role=slider]]:hidden">
            <VolumeControl
              tone="hud"
              volume={sound.volume}
              muted={sound.muted}
              onVolumeChange={sound.setVolume}
              onMutedChange={sound.setMuted}
            />
          </div>
        )}
        {captions ? <CaptionControl captions={captions} /> : null}
        <button
          type="button"
          className="hud-icon-btn"
          onClick={onToggleFullscreen}
          aria-label={fullscreenLabel}
          title={fullscreenLabel}
        >
          {fullscreen ? <Minimize aria-hidden="true" /> : <Maximize aria-hidden="true" />}
        </button>
      </div>
    </div>
  );
}

function captionMenu({ choices, selected }: LiveCaptions, t: Translate) {
  const counts = new Map<string, number>();
  const tracks = choices.map(({ track, number }) => {
    const label = track.label.trim() || t("web.player.audioMenu.trackFallback", { number });
    counts.set(label, (counts.get(label) ?? 0) + 1);
    return { track, number, label };
  });
  // Two services can carry the same label. Keep their stable track numbers
  // even if a late arrival changes the browser's track order.
  for (const option of tracks) {
    const { label, number } = option;
    if (counts.get(label) !== 1) {
      option.label = t("web.subtitles.translate.trackNumbered", { label, number });
    }
  }
  const off = { track: null, number: 0, label: t("web.subtitles.menu.off") };
  const active = tracks.find(({ track }) => track === selected) ?? off;
  return {
    options: [off, ...tracks],
    label: t("web.subtitles.menu.triggerWithValue", { value: active.label }),
  };
}

function CaptionControl({ captions }: { captions: LiveCaptions }) {
  const t = useT();
  const anchor = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const menu = captions.choices.length > 1 ? captionMenu(captions, t) : null;
  if (open && !menu) setOpen(false);
  const label =
    menu?.label ?? t(captions.on ? "web.tv.live.captions.off" : "web.tv.live.captions.on");
  return (
    <div ref={anchor} className="relative" data-holds-controls={open ? "" : undefined}>
      <button
        type="button"
        className="hud-icon-btn"
        onClick={menu ? () => setOpen(!open) : captions.toggle}
        aria-pressed={menu ? undefined : captions.on}
        aria-haspopup={menu ? "menu" : undefined}
        aria-expanded={menu ? open : undefined}
        aria-label={label}
        title={label}
      >
        {captions.on ? <Captions aria-hidden="true" /> : <CaptionsOff aria-hidden="true" />}
      </button>
      {open && menu && (
        <PlayerMenuSurface
          title={t("web.subtitles.menu.tracksLabel")}
          anchorRef={anchor}
          className="hud-popover w-[17rem] max-w-[calc(100vw-6rem)]"
          onClose={() => setOpen(false)}
        >
          <div className="hud-scroll-list">
            {menu.options.map(({ track, number, label }) => (
              <button
                type="button"
                key={number}
                role="menuitemradio"
                aria-checked={track === captions.selected}
                className="hud-item"
                onClick={() => {
                  captions.select(track);
                  setOpen(false);
                }}
              >
                <span aria-hidden="true" className="hud-check">
                  {track === captions.selected ? <Check /> : null}
                </span>
                <span dir="auto" className="truncate" title={label}>
                  {label}
                </span>
              </button>
            ))}
          </div>
        </PlayerMenuSurface>
      )}
    </div>
  );
}
