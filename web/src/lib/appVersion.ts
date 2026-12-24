/**
 * An app version with its build, the way the apps' own About screens and the
 * stores write it: "1.3.0 (31)". The build stands alone when the client
 * reported no version, and the result is empty when it reported neither.
 */
export function formatAppVersion(
  version: string | null | undefined,
  build: string | null | undefined,
): string {
  const v = version?.trim() ?? "";
  const b = build?.trim() ?? "";
  if (!b || b === v) return v;
  return v ? `${v} (${b})` : `(${b})`;
}

/** The client's name with its version and build: "Silo for iOS 1.3.0 (31)". */
export function formatClientVersion(client: {
  client_name?: string | null;
  client_version?: string | null;
  client_build?: string | null;
}): string {
  return [client.client_name?.trim(), formatAppVersion(client.client_version, client.client_build)]
    .filter(Boolean)
    .join(" ");
}
