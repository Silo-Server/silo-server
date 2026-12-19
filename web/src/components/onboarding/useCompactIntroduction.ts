import { useState } from "react";
import { useCompactOnboardingFlow } from "@/hooks/queries/onboarding";

/**
 * Opens the compact introduction on request. Each request reads the sheet
 * again, so it shows the profile's current choices rather than a cached
 * copy from before a save, and the sheet is ready only once that read has
 * answered. A failed read leaves `failed` with `retry`; `close` withdraws the
 * request, even while the read is still on its way.
 */
export function useCompactIntroduction() {
  const [requested, setRequested] = useState(false);
  const flow = useCompactOnboardingFlow({ enabled: requested });
  const sheet = flow.data?.steps.find((step) => step.kind === "sheet");
  const settled = requested && !flow.isFetching;
  const ready = settled && flow.isSuccess && sheet !== undefined;
  return {
    tourId: flow.data?.tour_id,
    sheet: ready ? sheet : undefined,
    loading: requested && !settled,
    failed: settled && !ready,
    open: () => {
      setRequested(true);
      // A cached flow would show at once; read it again first.
      if (flow.data !== undefined) void flow.refetch();
    },
    retry: () => void flow.refetch(),
    close: () => setRequested(false),
  };
}
