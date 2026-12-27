/**
 * Holes up to this wide do not end what is loaded: hls.js takes the picture over them. One
 * of a few pictures is left where a run of the packager ends in the middle of a segment and
 * the next begins.
 */
const HOLE_SECONDS = 0.5;

function endOverHoles(buffered: TimeRanges, first: number): number {
  let last = first;
  while (
    last + 1 < buffered.length &&
    buffered.start(last + 1) - buffered.end(last) <= HOLE_SECONDS
  )
    last++;
  return buffered.end(last);
}

/** How many seconds are loaded from the picture on, and whether there is only video past a hole. */
export function loadedFrom(video: HTMLVideoElement): { ahead: number; isPastHole: boolean } {
  const at = video.currentTime;
  const { buffered } = video;
  let isPastHole = false;
  for (let i = 0; i < buffered.length; i++) {
    if (buffered.start(i) <= at + 0.1 && buffered.end(i) > at + 0.1)
      return { ahead: endOverHoles(buffered, i) - at, isPastHole: false };
    isPastHole ||= buffered.start(i) > at;
  }
  return { ahead: 0, isPastHole };
}

/** The same for display: undefined with nothing loaded at the picture. */
export const loadedAhead = (video: HTMLVideoElement) => loadedFrom(video).ahead || undefined;
