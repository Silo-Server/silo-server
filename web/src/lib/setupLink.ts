/**
 * Setup links: https://connect.siloserver.org/setup#v1.<unpadded base64url
 * of the canonical server address>.<43-character app code>. The server
 * builds them (internal/appkeys SetupLink, the setup.universal_link of
 * createAppCode); the web only checks one before it shows or opens it, with
 * the shared vectors in setupLink.vectors.json.
 */
export const SETUP_LINK_PREFIX = "https://connect.siloserver.org/setup#";

export interface SetupLink {
  address: string;
  code: string;
}

const base64url = /^[A-Za-z0-9_-]+$/;

function decodeBase64url(text: string): string | null {
  if (!base64url.test(text) || text.length % 4 === 1) return null;
  try {
    const padded =
      text.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (text.length % 4)) % 4);
    const bytes = Uint8Array.from(atob(padded), (c) => c.charCodeAt(0));
    return new TextDecoder("utf-8", { fatal: true }).decode(bytes);
  } catch {
    return null;
  }
}

/**
 * Reads a setup link, or answers null for anything else. The address must be
 * an http or https address already in its one spelling, which the server
 * checks fully; here a lower-case host and no trailing slash, query or
 * fragment stand in for that.
 */
export function parseSetupLink(link: string): SetupLink | null {
  if (!link.startsWith(SETUP_LINK_PREFIX)) return null;
  const [version, encodedAddress, code, ...rest] = link.slice(SETUP_LINK_PREFIX.length).split(".");
  if (version !== "v1" || encodedAddress === undefined || code === undefined || rest.length > 0)
    return null;
  const address = decodeBase64url(encodedAddress);
  if (address === null || !isCanonicalAddress(address)) return null;
  // 32 bytes in unpadded base64url: 43 characters, the last of which
  // carries only 4 bits, so its two low bits must be zero.
  if (code.length !== 43 || !base64url.test(code) || !/[AEIMQUYcgkosw048]$/.test(code)) return null;
  return { address, code };
}

function isCanonicalAddress(address: string): boolean {
  let url: URL;
  try {
    url = new URL(address);
  } catch {
    return false;
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") return false;
  if (url.search || url.hash || address.endsWith("/")) return false;
  return url.origin + url.pathname.replace(/\/$/, "") === address;
}
