import type { NodePairingConnections } from "@/hooks/queries/admin/nodePairings";

// Addresses for Admin > Nodes > Add a Mac: which server address the Mac
// should use for each connection choice, and when to pin the server's TLS key.

export type Connection = "local" | "tailscale" | "custom";

/** Host names and addresses that stay on a home network or a tailnet. */
export function isPrivateHost(host: string): boolean {
  const h = host.toLowerCase().replace(/^\[|\]$/g, "");
  if (h === "localhost" || h.endsWith(".local") || h.endsWith(".ts.net")) return true;
  const v4 = h.match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)$/);
  if (v4) {
    const [a, b] = [Number(v4[1]), Number(v4[2])];
    return (
      a === 10 ||
      a === 127 ||
      (a === 172 && b >= 16 && b <= 31) ||
      (a === 192 && b === 168) ||
      (a === 100 && b >= 64 && b <= 127)
    );
  }
  // An IPv6 literal (URL keeps its brackets, stripped above) in fc00::/7;
  // a name such as fdroid.example.com is not one.
  return h.includes(":") && (h.startsWith("fc") || h.startsWith("fd"));
}

function isTailnetHost(host: string): boolean {
  const v4 = host.match(/^100\.(\d+)\./);
  return (
    host.toLowerCase().endsWith(".ts.net") ||
    (v4 !== null && Number(v4[1]) >= 64 && Number(v4[1]) <= 127)
  );
}

export function parseURL(value: string): URL | null {
  try {
    const url = new URL(value.trim());
    return url.protocol === "http:" || url.protocol === "https:" ? url : null;
  } catch {
    return null;
  }
}

/** The address the dialog starts from for each connection choice. */
export function defaultServerAddress(
  connection: Connection,
  connections: NodePairingConnections | undefined,
  origin: string,
): string {
  const page = parseURL(origin);
  if (connection === "tailscale") {
    const provider = connections?.endpoints.find(
      (e) => e.kind === "provider" && e.provider === "tailscale" && e.url,
    );
    if (provider?.url) return provider.url;
    return page && isTailnetHost(page.hostname) ? page.origin : "";
  }
  if (connection === "local") {
    const local = connections?.local_route?.url;
    if (local) return local;
    return page && isPrivateHost(page.hostname) ? page.origin : "";
  }
  return page?.origin ?? "";
}

/** The port a URL reaches, named or implied by its scheme. */
function effectivePort(url: URL): string {
  return url.port || (url.protocol === "https:" ? "443" : "80");
}

/**
 * The LAN TLS pin to send with an address, when the address reaches this
 * server's API port directly: the configured local address's host and port,
 * in either scheme (the listener answers TLS on the same port), or, for the
 * Local network and Tailscale choices, any plain http address. A Custom
 * address is meant for a reverse proxy, so it gets the pin only when it is
 * the local address. A https address elsewhere is a reverse proxy or the
 * Tailscale plugin, which present their own certificates.
 */
export function pinFor(
  address: URL | null,
  connection: Connection,
  connections: NodePairingConnections | undefined,
): string | undefined {
  const pin = connections?.local_route?.spki_sha256;
  if (!address || !pin) return undefined;
  const local = parseURL(connections?.local_route?.url ?? "");
  if (
    local &&
    local.hostname === address.hostname &&
    effectivePort(local) === effectivePort(address)
  ) {
    return pin;
  }
  return connection !== "custom" && address.protocol === "http:" ? pin : undefined;
}
