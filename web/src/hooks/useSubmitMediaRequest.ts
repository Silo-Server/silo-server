import { useCallback, useState } from "react";
import type { RequestMediaResult } from "@/api/types";
import { listRequestOptionsV2 } from "@/api/v2/requests";
import { useRequestOptionPrompt, type RequestAction } from "@/hooks/useRequestOptionPrompt";
import { useCreateMediaRequest, useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { requestInputFromMediaResult } from "@/lib/mediaRequests";

function resultKey(item: Pick<RequestMediaResult, "media_type" | "tmdb_id">): string {
  return `${item.media_type}-${item.tmdb_id}`;
}

/**
 * Requests TMDB results from a list of cards and tracks which cards have a
 * request in flight. Each card waits on its own call: a second `mutate()`
 * would detach the first call's callbacks, leaving that card on "Sending".
 * The shared mutation still shows the success and failure toasts.
 */
export function useSubmitMediaRequest() {
  const status = useRequestFeatureStatus();
  const options = useRequestOptionPrompt();
  const { mutateAsync } = useCreateMediaRequest();
  const [pendingKeys, setPendingKeys] = useState<ReadonlySet<string>>(() => new Set());

  function submit(item: RequestMediaResult, action?: RequestAction) {
    const input = requestInputFromMediaResult(item);
    if (
      action === "version" ||
      action === "settings" ||
      status.data?.request_options_supported ||
      status.data?.request_results_supported ||
      status.data?.request_versions_supported
    ) {
      return options.start({
        action,
        title: item.title,
        load: (signal) => listRequestOptionsV2(item.media_type, item.tmdb_id, signal),
        send: (chosen) => mutateAsync({ ...input, ...chosen }),
      });
    }
    const key = resultKey(item);
    setPendingKeys((prev) => new Set(prev).add(key));
    mutateAsync(input)
      // The mutation's own onError already reported the failure.
      .catch(() => {})
      .finally(() => {
        setPendingKeys((prev) => {
          if (!prev.has(key)) return prev;
          const next = new Set(prev);
          next.delete(key);
          return next;
        });
      });
  }

  const isSubmitting = useCallback(
    (item: Pick<RequestMediaResult, "media_type" | "tmdb_id">) =>
      status.isLoading || options.busy || pendingKeys.has(resultKey(item)),
    [pendingKeys, status.isLoading, options.busy],
  );

  return { submit, isSubmitting, options };
}
