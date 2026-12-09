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
  return h.startsWith("fc") || h.startsWith("fd");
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

/**
 * The LAN TLS pin to send with an address, when the address reaches this
 * server's API port directly: plain http there (the listener answers TLS on
 * the same port), or the configured local address itself. A https address
 * elsewhere is a reverse proxy or the Tailscale plugin, which present their
 * own certificates.
 */
export function pinFor(
  address: URL | null,
  connections: NodePairingConnections | undefined,
): string | undefined {
  const pin = connections?.local_route?.spki_sha256;
  if (!address || !pin) return undefined;
  const local = parseURL(connections?.local_route?.url ?? "");
  if (address.protocol === "http:") return pin;
  return local && local.host === address.host ? pin : undefined;
}
