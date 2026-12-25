import { useQuery } from "@tanstack/react-query";

import { ebookReaderProgressQueryKey, fetchEbookReaderProgress } from "@/reader/FoliateBookReader";

/**
 * Where the reader was left, asked of the server each time the reader opens. Until the answer the
 * data can be older than what another tab or device has saved.
 */
export function useEbookReaderProgress(contentID: string | undefined) {
  return useQuery({
    queryKey: ebookReaderProgressQueryKey(contentID),
    queryFn: () => fetchEbookReaderProgress(contentID!),
    enabled: !!contentID,
    staleTime: 0,
    // A later answer could swap the open file.
    refetchOnReconnect: false,
  });
}
