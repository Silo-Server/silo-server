/**
 * Reports whether an address is only reachable from the server itself.
 *
 * On any other device a loopback address resolves to that device, so handing
 * one out sends people chasing a broken connection instead of an unset
 * setting. `jellyfin_compat.public_url` defaults to http://127.0.0.1:8096.
 */
export function isLoopbackURL(rawURL: string): boolean {
  let host: string;
  try {
    host = new URL(rawURL).hostname.toLowerCase();
  } catch {
    return false;
  }
  // Strip the brackets URL parsing keeps around IPv6 literals.
  host = host.replace(/^\[|\]$/g, "");
  return (
    host === "localhost" ||
    host === "::1" ||
    host === "0.0.0.0" ||
    host.endsWith(".localhost") ||
    /^127\./.test(host)
  );
}
