/** The address with a scheme in front when none was typed, and no slash at the end. */
export function withScheme(address: string, defaultScheme: "https" | "http" = "https"): string {
  const trimmed = address.trim().replace(/\/+$/, "");
  if (trimmed === "" || /^[a-z][a-z0-9+.-]*:\/\//i.test(trimmed)) return trimmed;
  return `${defaultScheme}://${trimmed}`;
}

/** Whether the server would take it: a web address with a host. */
export function isWebAddress(address: string): boolean {
  // Some browsers read a space in the host as %20 instead of refusing it.
  if (/\s/.test(address)) return false;
  try {
    const { protocol, hostname } = new URL(address);
    return (protocol === "https:" || protocol === "http:") && hostname !== "";
  } catch {
    return false;
  }
}

/**
 * Whether the server would take it as an origin-only address (`server.local_url`):
 * http(s) with a host and optional port, and no path, query, fragment, or userinfo.
 */
export function isOriginAddress(address: string): boolean {
  const trimmed = address.trim().replace(/\/+$/, "");
  if (!isWebAddress(trimmed)) return false;
  if (trimmed.includes("?") || trimmed.includes("#")) return false;
  try {
    const parsed = new URL(trimmed);
    return (
      parsed.pathname === "/" &&
      parsed.search === "" &&
      parsed.hash === "" &&
      parsed.username === "" &&
      parsed.password === ""
    );
  } catch {
    return false;
  }
}

const HOME_ENDINGS = /\.(local|localhost|lan|home|internal|home\.arpa|test)$/;
const LAN_ENDINGS = /\.(local|lan|home|internal|home\.arpa)$/;

function isPrivateIPv4(host: string): boolean {
  const match = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(host);
  if (!match) return false;
  const octets = match.slice(1).map(Number);
  if (octets.some((octet) => octet > 255)) return false;
  const [a, b] = octets;
  return a === 10 || (a === 172 && b! >= 16 && b! <= 31) || (a === 192 && b === 168);
}

export type PageLocation = Pick<Location, "protocol" | "hostname" | "port" | "origin">;

/** This page's current location, isolated so tests under vmThreads can substitute it. */
export function currentLocation(): PageLocation {
  return window.location;
}

/**
 * This page's own address when it looks like one people can use from anywhere:
 * a domain over https, not a number or a name that only a home network knows.
 */
export function publicOrigin({
  protocol,
  hostname,
  origin,
}: Pick<Location, "protocol" | "hostname" | "origin">): string | null {
  const domain = /^(?=.*[a-z])[a-z0-9-]+(\.[a-z0-9-]+)+$/i.test(hostname);
  return protocol === "https:" && domain && !HOME_ENDINGS.test(hostname) ? origin : null;
}

/**
 * This page's own address when it looks like a reachable address on the home
 * network: a private IP or local name, never loopback or a public domain.
 */
export function localOrigin({
  protocol,
  hostname,
  origin,
}: Pick<Location, "protocol" | "hostname" | "origin">): string | null {
  if (protocol !== "http:" && protocol !== "https:") return null;
  const host = hostname.toLowerCase().replace(/^\[|\]$/g, "");
  if (
    host === "" ||
    host === "localhost" ||
    host.endsWith(".localhost") ||
    host === "::1" ||
    /^127(\.\d{1,3}){3}$/.test(host)
  ) {
    return null;
  }
  const singleLabel = /^(?=.*[a-z])[a-z0-9-]+$/.test(host);
  const ulaIPv6 = /^f[cd][0-9a-f]{0,2}:/.test(host);
  return isPrivateIPv4(host) || ulaIPv6 || singleLabel || LAN_ENDINGS.test(host) ? origin : null;
}
