import { useQuery } from "@tanstack/react-query";

import { v2 } from "@/api/v2/request";

export const serverConnectionKeys = {
  all: () => ["system", "connections"] as const,
};

// The public address only changes when an admin edits server settings.
const SERVER_CONNECTIONS_STALE_MS = 5 * 60 * 1000;

/**
 * The configured public address of the server (an origin, never a path), or
 * null when none is set. Any signed-in user can read it.
 */
export function usePublicServerURL({ enabled = true }: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: serverConnectionKeys.all(),
    queryFn: () => v2("GET /api/v2/system/connections"),
    select: (document) => {
      for (const endpoint of document.endpoints) {
        if (endpoint.kind === "public") return endpoint.url;
      }
      return null;
    },
    enabled,
    staleTime: SERVER_CONNECTIONS_STALE_MS,
    // Saving server.public_url does not touch this key, so drop the cached
    // result when the page unmounts: re-entry then waits for a current read.
    gcTime: 0,
    // Callers fall back to the page address, so a failure is not retried.
    retry: false,
  });
}
