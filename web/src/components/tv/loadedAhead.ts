/** How many seconds are loaded from the picture on, without a gap, and whether there is only video past a hole. */
export function loadedFrom(video: HTMLVideoElement): { ahead: number; isPastHole: boolean } {
  const at = video.currentTime;
  const { buffered } = video;
  let isPastHole = false;
  for (let i = 0; i < buffered.length; i++) {
    if (buffered.start(i) <= at + 0.1 && buffered.end(i) > at + 0.1)
      return { ahead: buffered.end(i) - at, isPastHole: false };
    isPastHole ||= buffered.start(i) > at;
  }
  return { ahead: 0, isPastHole };
}

/** The same for display: undefined with nothing loaded at the picture. */
export const loadedAhead = (video: HTMLVideoElement) => loadedFrom(video).ahead || undefined;
