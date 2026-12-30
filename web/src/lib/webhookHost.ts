/**
 * What the private-address switch does to a webhook host. An address literal
 * follows the Private ranges in internal/netguard/netguard.go; keep the two in
 * step. A name is "unknown": only the server can say what it resolves to.
 */
export type WebhookHostKind = "private" | "public" | "unknown";

const PRIVATE_V4: readonly RegExp[] = [
  /^(10|127)\./,
  /^100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\./,
  /^172\.(1[6-9]|2\d|3[01])\./,
  /^192\.(168|0\.0|0\.2|88\.99)\./,
  /^198\.(1[89]|51\.100)\./,
  /^203\.0\.113\./,
];

/** Unique local, site-local, documentation and NAT64 addresses. */
const PRIVATE_V6 = /^(::1$|f[cd]|fe[c-f]|2001:db8:|64:ff9b::)/;

export function webhookHostKind(host: string): WebhookHostKind {
  const name = host.toLowerCase();
  if (name === "localhost") return "private";
  if (/^\d+\.\d+\.\d+\.\d+$/.test(name)) return kindOfV4(name);
  if (!name.includes(":")) return "unknown";
  let v6: string;
  try {
    // URL shortens the address, so each one has a single spelling below.
    v6 = new URL(`http://[${name}]`).hostname.slice(1, -1);
  } catch {
    return "unknown";
  }
  const mapped = v6.match(/^::ffff:([0-9a-f]+):([0-9a-f]+)$/);
  if (mapped) {
    const [high, low] = [parseInt(mapped[1]!, 16), parseInt(mapped[2]!, 16)];
    return kindOfV4([high >> 8, high & 255, low >> 8, low & 255].join("."));
  }
  return PRIVATE_V6.test(v6) ? "private" : "public";
}

function kindOfV4(address: string): WebhookHostKind {
  return PRIVATE_V4.some((range) => range.test(address)) ? "private" : "public";
}
