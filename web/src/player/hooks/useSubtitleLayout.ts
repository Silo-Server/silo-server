import { useEffect, useMemo, useState, type CSSProperties, type RefObject } from "react";
import { computeSubtitleFontScale, computeSubtitlePositionStyle } from "@/lib/subtitleAppearance";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import type { VideoFitMode } from "../types";
import { useElementSize } from "./useElementSize";
import { computeCoverCrop, NO_COVER_CROP, type CoverCrop } from "../utils/assFillMargins";

export interface SubtitleLayout {
  positionStyle: CSSProperties;
  /** Multiplier for cue font size so text scales with the player window. */
  fontScale: number;
  /** Portion of the video hidden past each edge by Fill; zero in Fit. */
  coverCrop: CoverCrop;
  /** The video's intrinsic width / height, 0 until its metadata loads. */
  videoAspect: number;
}

/**
 * Tracks the player container size and the video's intrinsic aspect ratio,
 * then produces a position CSS style and a font scale. The Bottom position is
 * anchored to the player window, while Lower Third and Top are anchored to a
 * 16:9 reference frame centered on the actually-rendered video area. Fill mode
 * anchors subtitles to the visible viewport because the video's outer edges
 * are cropped. Falls back to container-relative percentages and scale 1 until
 * measurements are available.
 */
export function useSubtitleLayout(
  containerRef: RefObject<HTMLElement | null>,
  videoRef: RefObject<HTMLVideoElement | null>,
  position: SubtitleAppearance["position"],
  videoFit: VideoFitMode = "contain",
): SubtitleLayout {
  const { width, height } = useElementSize(containerRef);
  const [videoAspect, setVideoAspect] = useState(0);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const update = () => {
      if (video.videoWidth > 0 && video.videoHeight > 0) {
        setVideoAspect(video.videoWidth / video.videoHeight);
      }
    };
    update();
    video.addEventListener("loadedmetadata", update);
    video.addEventListener("resize", update);
    return () => {
      video.removeEventListener("loadedmetadata", update);
      video.removeEventListener("resize", update);
    };
  }, [videoRef]);

  return useMemo(
    () => ({
      positionStyle: computeSubtitlePositionStyle(position, width, height, videoAspect, videoFit),
      fontScale: computeSubtitleFontScale(width, height, videoFit),
      coverCrop:
        videoFit === "cover" ? computeCoverCrop(width, height, videoAspect) : NO_COVER_CROP,
      videoAspect,
    }),
    [position, width, height, videoAspect, videoFit],
  );
}
