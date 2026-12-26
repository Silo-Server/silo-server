import type { LiveStalls } from "@/api/v2/tvLive";
import "@/styles/player-hud.css";
import { useEffect, useState, type RefObject } from "react";
import { Info } from "lucide-react";
import type HlsType from "hls.js";

import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { PlaybackInfoPanel } from "@/player/components/PlaybackInfoPanel";

import { buildLiveInfoSections, type LiveRuntimeStats } from "./liveInfoSections";
import type { LivePlayback } from "./livePlaybackText";
import { loadedAhead } from "./loadedAhead";

/** What the live player lends its overlay: its media and whether its controls show. */
export interface LivePlayerMedia {
  videoRef: RefObject<HTMLVideoElement | null>;
  hlsRef: RefObject<HlsType | null>;
  shown: boolean;
}

function measure(
  videoRef: LivePlayerMedia["videoRef"],
  hlsRef: LivePlayerMedia["hlsRef"],
  root: HTMLElement | null,
): LiveRuntimeStats {
  const video = videoRef.current;
  if (!video) return {};
  const hls = hlsRef.current;
  const quality = video.getVideoPlaybackQuality?.();
  let behindLive: number | undefined =
    hls && Number.isFinite(hls.latency) ? hls.latency : undefined;
  if (behindLive === undefined && video.seekable.length > 0) {
    behindLive = video.seekable.end(video.seekable.length - 1) - video.currentTime;
  }
  return {
    playerWidth: root?.clientWidth,
    playerHeight: root?.clientHeight,
    videoWidth: video.videoWidth || undefined,
    videoHeight: video.videoHeight || undefined,
    droppedFrames: quality?.droppedVideoFrames ?? null,
    bufferAhead: loadedAhead(video),
    behindLive,
  };
}

const NO_STALLS = (): LiveStalls => ({ count: 0, ms: 0 });

/**
 * The live player's playback information: a button under the channel bar at
 * the top, and the panel it opens, the on-demand player's own
 * (`PlaybackInfoPanel`). It says what the channel's
 * stream is, what the server does with it and why (the session's `playback`,
 * as its heartbeats bring it), how the channel runs on the server, and what
 * this player measures, with the ids support asks for.
 */
export function LivePlaybackInfo({
  media,
  sessionId,
  playback,
  stalls = NO_STALLS,
}: {
  media: LivePlayerMedia;
  sessionId: string;
  playback: LivePlayback | undefined;
  /** How often the session's picture stood still, as it is when asked. */
  stalls?: () => LiveStalls;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const [runtime, setRuntime] = useState<LiveRuntimeStats>({});
  const [panel, setPanel] = useState<HTMLElement | null>(null);

  const { videoRef, hlsRef } = media;
  useEffect(() => {
    if (!open) return;
    const root = panel?.parentElement ?? null;
    const collect = () => setRuntime(measure(videoRef, hlsRef, root));
    collect();
    const id = setInterval(collect, 1000);
    return () => clearInterval(id);
  }, [open, videoRef, hlsRef, panel]);

  const sections = open ? buildLiveInfoSections(t, sessionId, playback, runtime, stalls()) : [];

  return (
    <>
      <div
        className={cn(
          "hud-live-info absolute end-[max(1rem,env(safe-area-inset-right))] top-[max(5rem,calc(env(safe-area-inset-top)+4.5rem))] z-50 transition-opacity duration-300 motion-reduce:transition-none sm:end-[max(2rem,env(safe-area-inset-right))]",
          media.shown || open ? "opacity-100" : "pointer-events-none opacity-0",
        )}
      >
        <button
          type="button"
          className="hud-icon-btn"
          aria-pressed={open}
          aria-label={t("web.player.controls.playbackInfo")}
          title={t("web.player.controls.playbackInfo")}
          onClick={() => setOpen((v) => !v)}
        >
          <Info aria-hidden="true" />
        </button>
      </div>
      {open ? (
        <PlaybackInfoPanel
          ref={setPanel}
          sections={sections}
          onClose={() => setOpen(false)}
          tabIndex={0}
          onKeyDown={(event) => {
            // Let the browser scroll this panel before the document's channel
            // and playback shortcuts can retune, seek or pause the picture.
            if (
              ["PageUp", "PageDown", "Home", "End", "ArrowUp", "ArrowDown", " "].includes(event.key)
            )
              event.stopPropagation();
          }}
          data-testid="live-playback-info"
          // The player's controls stay up while it is open.
          data-holds-controls=""
          className="hud-live-info max-h-[max(10rem,calc(100%-6rem-var(--live-hud-height,14rem)))] w-[min(22rem,calc(100vw-2rem))]"
          headerClassName="sticky top-0 bg-[var(--hud-ink)]"
          valueClassName="min-w-0 break-words"
        />
      ) : null}
    </>
  );
}
