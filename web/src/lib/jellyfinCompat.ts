import type { JellyfinCompatStatus } from "@/api/types";

type JellyfinWebInstallStatus = Pick<JellyfinCompatStatus, "installed_version" | "pinned_version">;

function normalizeJellyfinCompatVersion(version?: string | null): string {
  return version?.trim().replace(/^[vV]/, "") ?? "";
}

export function hasPinnedJellyfinWebInstalled(status?: JellyfinWebInstallStatus | null): boolean {
  if (!status) return false;

  const installedVersion = normalizeJellyfinCompatVersion(status.installed_version);
  const pinnedVersion = normalizeJellyfinCompatVersion(status.pinned_version);

  return installedVersion !== "" && pinnedVersion !== "" && installedVersion === pinnedVersion;
}

function parseAddress(raw: string): URL | null {
  const trimmed = raw.trim();
  try {
    return new URL(trimmed.includes("://") ? trimmed : `http://${trimmed}`);
  } catch {
    return null;
  }
}

/**
 * Whether an address only works on the server itself: a loopback address, or
 * 0.0.0.0 and ::, which older servers accepted. `jellyfin_compat.public_url`
 * defaults to http://127.0.0.1:8096, and on a phone or TV that is the phone or
 * TV.
 */
export function isServerOnlyAddress(raw: string): boolean {
  // URL parsing keeps the brackets around IPv6 literals.
  const host = parseAddress(raw)
    ?.hostname.toLowerCase()
    .replace(/^\[|\]$/g, "");
  if (!host) return false;
  return (
    host === "localhost" ||
    host.endsWith(".localhost") ||
    host === "::1" ||
    host === "::" ||
    host === "0.0.0.0" ||
    /^127(\.\d{1,3}){3}$/.test(host)
  );
}

/**
 * Whether an address can never work, such as one with an impossible port or
 * a wildcard host, which older servers accepted. The server tells apps no
 * address then (publicurl.Classify), so the admin has to see why. Blank is not invalid.
 */
export function isInvalidAddress(raw: string): boolean {
  if (raw.trim() === "") return false;
  const url = parseAddress(raw);
  return (
    url === null ||
    !/^https?:\/\//i.test(raw.trim()) ||
    url.port === "0" ||
    url.hostname.includes("*") ||
    url.username !== "" ||
    /[?#]/.test(raw)
  );
}

/**
 * The address Jellyfin apps can probably use, from the server's public URL and
 * the port the Jellyfin API listens on. Only a plain http public URL gives one:
 * https means a proxy, and nothing says which name it serves Jellyfin apps on.
 * A listener on loopback also needs a proxy.
 */
export function suggestJellyfinAddress(publicURL: string, listen: string | undefined) {
  const url = parseAddress(publicURL);
  const port = /:(\d+)$/.exec(listen ?? "")?.[1];
  if (/^(127\.|localhost:|\[::1\])/i.test(listen ?? "")) return undefined;
  if (!port || url?.protocol !== "http:" || isServerOnlyAddress(publicURL)) return undefined;
  return `http://${url.hostname}:${port}`;
}
