import { useCallback, useEffect, useState } from "react";
import { isTransientV2Error } from "@/api/v2/request";
import { useWatchTrickplay } from "@/hooks/queries/trickplay";

/**
 * Defers non-critical trickplay manifest fetches until playback starts (or a
 * short fallback timer fires) so they do not contend with initial media bytes.
 */
export function useDeferredWatchTrickplay(
  contentId: string,
  mediaFileId: number | undefined,
  sessionId: string | null | undefined,
  available: boolean,
) {
  const [readySessionId, setReadySessionId] = useState<string | null>(null);

  useEffect(() => {
    if (!sessionId) return;
    const timer = setTimeout(() => setReadySessionId(sessionId), 1500);
    return () => clearTimeout(timer);
  }, [sessionId]);

  const markReady = useCallback(() => {
    if (sessionId) setReadySessionId(sessionId);
  }, [sessionId]);

  const ready = Boolean(sessionId) && readySessionId === sessionId;
  const query = useWatchTrickplay(contentId, mediaFileId, available && ready);
  // A failed refresh retains query data. A terminal response withdraws the
  // cached previews; transient failures keep them until the query recovers.
  const trickplay =
    available && (!query.isError || isTransientV2Error(query.error)) ? (query.data ?? null) : null;
  return { query, trickplay, markReady };
}
