import { useCallback, useEffect, useState, type RefObject } from "react";

import { getPersistedVolume, persistVolume } from "@/player/components/VolumeControl";

/** One press of an arrow key, the library player's step. */
const STEP = 0.05;

export interface LiveVolume {
  /** 0 to 1, the level under a mute too. */
  volume: number;
  muted: boolean;
  setVolume: (volume: number) => void;
  setMuted: (muted: boolean) => void;
  toggleMute: () => void;
  /** Up or down one step, as the library player's arrow keys do it. */
  nudge: (direction: 1 | -1) => void;
}

/**
 * The live player's sound, shared with the library player: it starts at the
 * level and mute that player last kept, and keeps its own changes in the
 * same place, so a viewer sets the volume once for both.
 *
 * The video element is the one source of truth. Every change goes to it and
 * comes back by its `volumechange`, which is also where it is remembered.
 */
export function useLiveVolume(videoRef: RefObject<HTMLVideoElement | null>): LiveVolume {
  const [state, setState] = useState(getPersistedVolume);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const kept = getPersistedVolume();
    video.volume = Math.max(0, Math.min(1, Number.isFinite(kept.volume) ? kept.volume : 1));
    video.muted = kept.muted;
    const onVolume = () => {
      setState({ volume: video.volume, muted: video.muted });
      persistVolume(video.volume, video.muted);
    };
    video.addEventListener("volumechange", onVolume);
    return () => video.removeEventListener("volumechange", onVolume);
  }, [videoRef]);

  const setMuted = useCallback(
    (muted: boolean) => {
      const video = videoRef.current;
      if (video) video.muted = muted;
    },
    [videoRef],
  );
  const setVolume = useCallback(
    (volume: number) => {
      const video = videoRef.current;
      if (!video) return;
      video.volume = Math.max(0, Math.min(1, volume));
      // Moving the slider off silence is asking for sound.
      if (volume > 0 && video.muted) video.muted = false;
    },
    [videoRef],
  );
  const toggleMute = useCallback(() => {
    const video = videoRef.current;
    if (video) video.muted = !video.muted;
  }, [videoRef]);
  const nudge = useCallback(
    (direction: 1 | -1) => {
      const video = videoRef.current;
      if (video) video.volume = Math.max(0, Math.min(1, video.volume + direction * STEP));
    },
    [videoRef],
  );

  return { ...state, setVolume, setMuted, toggleMute, nudge };
}
