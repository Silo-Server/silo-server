/** Detects Firefox while excluding SeaMonkey's compatibility user-agent token. */
export function isFirefoxUserAgent(userAgent: string): boolean {
  return /firefox/i.test(userAgent) && !/seamonkey/i.test(userAgent);
}

/**
 * Detects a Chromium media stack: Chrome, Edge, Opera and other Chromium
 * browsers on desktop and Android. Their iOS builds (CriOS, EdgiOS, OPiOS) run
 * WebKit's media loader, so they are excluded.
 */
export function isChromiumUserAgent(userAgent: string): boolean {
  return /(?:Chrome|Chromium)\//.test(userAgent) && !/(?:CriOS|EdgiOS|OPiOS)\//.test(userAgent);
}

/**
 * Whether the media element starts an MP4 on its container default audio track,
 * the first one flagged. Chromium's demuxer does since version 115, for MP4
 * only. A TV can put its own player behind a Chromium user agent, so TVs are
 * left out.
 */
export function playsMP4DefaultAudioTrack(userAgent: string): boolean {
  const version = Number(/(?:Chrome|Chromium)\/(\d+)/.exec(userAgent)?.[1]);
  return isChromiumUserAgent(userAgent) && version >= 115 && !/Web0S|Tizen|CrKey/i.test(userAgent);
}
