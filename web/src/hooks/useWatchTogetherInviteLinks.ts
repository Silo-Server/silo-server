import { useMemo } from "react";
import { usePublicServerURL } from "@/hooks/queries/serverConnections";
import { buildWatchTogetherInviteUrls } from "@/lib/watchTogether";

/**
 * The links the host can copy for a room, the best one first. While `isLoading`
 * the public one may still be missing, so hold the copy button until then. A
 * failed read leaves the page's own link.
 */
export function useWatchTogetherInviteLinks(invitePath: string | null | undefined) {
  const { data: publicUrl, isLoading } = usePublicServerURL({ enabled: Boolean(invitePath) });
  const links = useMemo(
    () => buildWatchTogetherInviteUrls(invitePath, publicUrl),
    [invitePath, publicUrl],
  );
  return { links, isLoading };
}
