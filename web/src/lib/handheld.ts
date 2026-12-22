/** The parts of `navigator` handheld detection reads. */
export interface HandheldNavigator {
  userAgent: string;
  maxTouchPoints?: number;
}

/**
 * Whether this browser runs on a phone or tablet, where the Set up a phone
 * or tablet panel and the offer after signing up show "Continue in the Silo
 * App" instead of a QR code. iPadOS asks for desktop sites and reports a Mac
 * user agent, so a "Macintosh" with a touch screen counts as an iPad: no Mac
 * has one.
 */
export function isHandheldDevice(
  nav: HandheldNavigator | undefined = globalThis.navigator,
): boolean {
  if (!nav) return false;
  const ua = nav.userAgent;
  if (/iPhone|iPad|iPod|Android|Mobile/i.test(ua)) return true;
  return /Macintosh/.test(ua) && (nav.maxTouchPoints ?? 0) > 1;
}
