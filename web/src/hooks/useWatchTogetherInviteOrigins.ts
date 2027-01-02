import { useMemo } from "react";
import { usePublicServerURL } from "@/hooks/queries/serverConnections";
import { watchTogetherInviteOrigins } from "@/lib/watchTogether";

/**
 * The addresses the host can put in an invite link, public first. Until the
 * public URL is read, or when that fails, it is the page's own alone, so a
 * slow server never holds up an invitation.
 */
export function useWatchTogetherInviteOrigins({ enabled }: { enabled: boolean }) {
  const { data: publicUrl } = usePublicServerURL({ enabled });
  return useMemo(() => watchTogetherInviteOrigins(publicUrl), [publicUrl]);
}
