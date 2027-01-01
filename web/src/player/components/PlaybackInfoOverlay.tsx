import { useEffect, useState } from "react";
import { buildPlaybackInfoSections, type RuntimePlaybackStats } from "../playback-info";
import type { DiskBufferContents } from "../diskBuffer";
import type { BrowserEngineOutput } from "../engine";
import type { PlanV3 } from "../protocol-v3";
import type { PlayerFileVersion } from "../types";
import { useAppLanguage } from "@/i18n";
import { PlaybackInfoPanel } from "./PlaybackInfoPanel";

interface PlaybackInfoOverlayProps {
  videoRef: React.RefObject<HTMLVideoElement | null>;
  containerRef: React.RefObject<HTMLDivElement | null>;
  streamUrl: string;
  /** The route the server chose, and the only description of what is on the wire. */
  plan: PlanV3;
  currentSourceVersion?: PlayerFileVersion;
  requestedVersion?: PlayerFileVersion;
  /** True while the browser decode engine plays the stream. */
  browserEngine?: boolean;
  browserOutput?: BrowserEngineOutput;
  diskBuffered?: DiskBufferContents | null;
  onClose: () => void;
}

export function PlaybackInfoOverlay({
  videoRef,
  containerRef,
  streamUrl,
  plan,
  currentSourceVersion,
  requestedVersion,
  browserEngine = false,
  browserOutput,
  diskBuffered,
  onClose,
}: PlaybackInfoOverlayProps) {
  useAppLanguage();
  const [runtimeStats, setRuntimeStats] = useState<RuntimePlaybackStats>({});

  // Poll runtime stats every second.
  useEffect(() => {
    function collect() {
      const video = videoRef.current;
      const container = containerRef.current;
      if (!video) return;

      const quality = (
        video as HTMLVideoElement & { getVideoPlaybackQuality?: () => VideoPlaybackQuality }
      ).getVideoPlaybackQuality?.();

      setRuntimeStats({
        playerWidth: container?.clientWidth,
        playerHeight: container?.clientHeight,
        videoWidth: video.videoWidth || undefined,
        videoHeight: video.videoHeight || undefined,
        droppedFrames: quality?.droppedVideoFrames ?? null,
        corruptedFrames: quality?.corruptedVideoFrames ?? null,
        currentTime: video.currentTime,
      });
    }

    collect();
    const id = setInterval(collect, 1000);
    return () => clearInterval(id);
  }, [videoRef, containerRef]);

  // Rebuilt on every render: the stats change every second anyway, and the
  // rows follow a language change.
  const sections = buildPlaybackInfoSections({
    streamUrl,
    plan,
    currentSourceVersion,
    requestedVersion,
    runtimeStats,
    browserEngine,
    browserOutput,
    diskBuffered,
  });

  return (
    <PlaybackInfoPanel
      sections={sections}
      onClose={onClose}
      className="max-h-[max(10rem,calc(100%-14rem))] w-[min(20rem,calc(100vw-2rem))]"
    />
  );
}
