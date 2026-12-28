/**
 * How long the picture may be missing. After an outage it often stands two or
 * three seconds longer than the sound.
 */
const MISSING_MS = 8_000;
/** A look this late says nothing: the browser held the page's timers back, and maybe its pictures too. */
const LATE_MS = 2_000;

/**
 * Notices a video whose decoder gives no picture and reports no error: the
 * sound plays on, or the stream is loaded and nothing is ever shown.
 *
 * The function returned is asked every half second or so, and says once each
 * `MISSING_MS` that the picture is missing. `playing` says that the player
 * should be showing one now: not paused, in a tab that is looked at (a hidden
 * one decodes no pictures), with the sound running or, before the first
 * picture, with some of the stream loaded.
 */
export function pictureWatch(video: HTMLVideoElement) {
  let shown = -1;
  let since = 0;
  let looked = 0;
  return (now: number, playing: boolean): boolean => {
    const late = now - looked > LATE_MS;
    looked = now;
    const quality = video.getVideoPlaybackQuality?.();
    if (!quality) return false;
    // Counted anew by an element whose decoder is set up anew.
    const pictures = quality.totalVideoFrames - quality.droppedVideoFrames;
    if (playing && pictures === shown && !late && now - since < MISSING_MS) return false;
    const missing = playing && pictures === shown && !late;
    shown = pictures;
    since = now;
    return missing;
  };
}
