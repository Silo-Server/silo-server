import type { MessageKey } from "@/i18n";

/** Whose row it is on a profile's page: the server's, the server's but changed here, or the profile's own. */
export type RowOrigin = "server" | "locked" | "yours";

export function rowOrigin(row: { own: boolean; locked?: boolean }): RowOrigin {
  if (row.own) return "yours";
  return row.locked ? "locked" : "server";
}

export const ROW_ORIGIN_LABELS: Record<RowOrigin, MessageKey> = {
  server: "web.home.rows.line.server",
  locked: "web.home.rows.line.locked",
  yours: "web.home.rows.line.yours",
};
