import { detectFormFactor } from "./form-factor";
import { networkInformation } from "./network-information";

export type PlaybackNetworkTier = "unmetered" | "metered" | "low_data";

/**
 * The network tier playback uses for quality selection:
 * - `low_data` when the browser reports Data Saver (`saveData: true`);
 * - `metered` on a cellular link without Data Saver;
 * - `unmetered` otherwise (including browsers that expose no link type).
 */
export function playbackNetworkTier(): PlaybackNetworkTier {
  const connection = networkInformation();
  if (connection?.saveData === true) return "low_data";
  if (connection?.type === "cellular") return "metered";
  return "unmetered";
}

/**
 * Whether the viewer pays for this link by the byte: Data Saver is on or the
 * browser reports cellular. Such a link is not tested, and a reading taken on
 * another link does not describe it. A browser that cannot report its link
 * type counts as unmetered.
 */
export function onMeteredConnection(): boolean {
  return playbackNetworkTier() !== "unmetered";
}

/**
 * Whether a phone or tablet cannot tell what link it is on (every browser on
 * iOS and iPadOS, Firefox, and Chromium when it reports "unknown"). It might
 * be on mobile data, so it runs no automatic test; Test speed stays available.
 */
export function handheldOnUnknownLink(): boolean {
  const type = networkInformation()?.type;
  if (type !== undefined && type !== "unknown") return false;
  const formFactor = detectFormFactor();
  if (formFactor === "phone" || formFactor === "tablet") return true;
  if (formFactor === "tv" || typeof navigator === "undefined") return false;
  const ua = navigator.userAgent ?? "";
  // Two handhelds pass for desktops: iPadOS Safari asks for desktop sites and
  // so sends a Mac user agent, which its touch screen gives away, and an
  // Android tablet's browser may name neither "Mobile" nor "Tablet".
  return (
    (/\bmacintosh\b/i.test(ua) && (navigator.maxTouchPoints ?? 0) > 1) || /\bandroid\b/i.test(ua)
  );
}

/** Transport label for reporting a probe result to the server. */
export function probeTransport(): "wifi" | "ethernet" | "cellular" | "other" {
  const type = networkInformation()?.type;
  return type === "wifi" || type === "ethernet" || type === "cellular" ? type : "other";
}
