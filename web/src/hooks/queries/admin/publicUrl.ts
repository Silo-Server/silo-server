import { useQuery } from "@tanstack/react-query";

import { v2, type V2Result } from "@/api/v2/request";
import { adminKeys } from "../keys";

export type PublicUrlStatus = V2Result<"GET /api/v2/admin/settings/public-url-status">;

/** Asks the server who can open `address`. Only the server judges addresses. */
export function readPublicUrlStatus(address: string, signal?: AbortSignal) {
  return v2("GET /api/v2/admin/settings/public-url-status", { query: { address }, signal });
}

/**
 * Who can open `address`, the public URL a form holds or the saved one, and
 * whether Silo uses it in links. The key sits under the server settings, so
 * every settings save refreshes it.
 */
export function usePublicUrlStatus(address: string) {
  const trimmed = address.trim();
  return useQuery({
    queryKey: [...adminKeys.serverSettings(), "public-url-status", trimmed] as const,
    queryFn: ({ signal }) => readPublicUrlStatus(trimmed, signal),
    enabled: trimmed !== "",
  });
}
