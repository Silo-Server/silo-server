import { useQuery } from "@tanstack/react-query";

import { v2, type V2Result } from "@/api/v2/request";
import { adminKeys } from "../keys";

export type PublicUrlStatus = V2Result<"GET /api/v2/admin/settings/public-url-status">;

/**
 * Asks the server who can open an unsaved address. It goes in the request
 * body: a pasted address can carry a password, and proxies log request URLs.
 */
export function checkPublicUrl(address: string, signal?: AbortSignal) {
  return v2("POST /api/v2/admin/settings/public-url-status", { body: { address }, signal });
}

/**
 * Who can open `address` and whether Silo uses it in links. `saved` says it is
 * the server's saved public URL, which is asked about without sending it. The
 * key sits under the server settings, so every settings save refreshes it.
 */
export function usePublicUrlStatus(address: string, { saved = true }: { saved?: boolean } = {}) {
  const trimmed = address.trim();
  return useQuery({
    queryKey: [...adminKeys.serverSettings(), "public-url-status", saved, trimmed] as const,
    queryFn: ({ signal }) =>
      saved
        ? v2("GET /api/v2/admin/settings/public-url-status", { signal })
        : checkPublicUrl(trimmed, signal),
    enabled: trimmed !== "",
  });
}
