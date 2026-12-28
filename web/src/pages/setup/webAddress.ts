/** The address with https:// in front when none was typed, and no slash at the end. */
export function withScheme(address: string): string {
  const trimmed = address.trim().replace(/\/+$/, "");
  if (trimmed === "" || /^[a-z][a-z0-9+.-]*:\/\//i.test(trimmed)) return trimmed;
  return `https://${trimmed}`;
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

const HOME_ENDINGS = /\.(local|localhost|lan|home|internal|home\.arpa|test)$/;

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
