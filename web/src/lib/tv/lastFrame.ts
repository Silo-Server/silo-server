import { useEffect } from "react";

/**
 * The last picture of a live channel, kept for a moment after its player
 * goes, so the channel tuned next loads over it, dimmed, instead of over
 * black. One small copy at a time; nothing is encoded or read back.
 *
 * The player copies its picture while it plays and once more as it goes, in
 * the same step that draws the next cover, so that cover has a picture from
 * its first paint. The copy belongs to the watching: it is let go when the
 * watch page goes or the profile changes (`useLastFrameScope`).
 */

/** A picture older than this belongs to some earlier watching, not to this tune. */
const KEEP_MS = 30_000;
/** Wide enough for a blurred backdrop, small enough to copy in a millisecond or two. */
const WIDTH = 480;

let kept: { canvas: HTMLCanvasElement; atMs: number } | null = null;

/** Copies what `video` shows now, if it shows anything. Never throws. */
export function keepLastFrame(video: HTMLVideoElement | null) {
  if (!video || video.readyState < 2 || video.videoWidth === 0) return;
  try {
    // One canvas, drawn over each time: a cover copies it when it mounts.
    const canvas = kept?.canvas ?? document.createElement("canvas");
    const width = Math.min(WIDTH, video.videoWidth);
    const height = Math.max(1, Math.round((width * video.videoHeight) / video.videoWidth));
    if (canvas.width !== width) canvas.width = width;
    if (canvas.height !== height) canvas.height = height;
    const context = canvas.getContext("2d");
    if (!context) return;
    context.drawImage(video, 0, 0, width, height);
    kept = { canvas, atMs: performance.now() };
  } catch {
    // A picture that cannot be copied leaves the plain backdrop.
  }
}

/** The kept picture, while it is recent. */
export function recentFrame(): HTMLCanvasElement | null {
  if (kept && performance.now() - kept.atMs > KEEP_MS) kept = null;
  return kept?.canvas ?? null;
}

/** Forgets the kept picture. */
export function releaseLastFrame() {
  kept = null;
}

/**
 * Holds the kept picture to one watching: it is let go when the caller goes
 * and when `scope` (the profile) changes, so a picture never shows behind
 * another profile's channel or after the viewer has left.
 */
export function useLastFrameScope(scope: string | undefined) {
  useEffect(() => releaseLastFrame, [scope]);
}
