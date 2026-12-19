import { useState } from "react";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { useCompactOnboardingFlow } from "@/hooks/queries/onboarding";

interface IntroductionSnapshot {
  tourId: string;
  sheet: OnboardingStep;
}

/**
 * Opens the compact introduction on request. Each request reads the sheet
 * again, so it shows the profile's current choices rather than a cached copy
 * from before a save, and the sheet is ready only once a read made after the
 * request has answered. From then on the sheet keeps that snapshot until
 * `close`: a background refetch (a reconnect, a window focus) must not
 * unmount an open sheet and discard what the person was choosing. A failed
 * read leaves `failed` with `retry`; `close` withdraws the request, even
 * while the read is still on its way.
 */
export function useCompactIntroduction() {
  // When the current request was made; 0 while none is pending or open.
  const [requestedAt, setRequestedAt] = useState(0);
  const [snapshot, setSnapshot] = useState<IntroductionSnapshot | null>(null);
  const requested = requestedAt > 0;
  const flow = useCompactOnboardingFlow({ enabled: requested });
  const fresh = requested && flow.isSuccess && flow.dataUpdatedAt >= requestedAt;
  const sheet = fresh ? flow.data?.steps.find((step) => step.kind === "sheet") : undefined;
  if (requested && snapshot === null && sheet && flow.data) {
    setSnapshot({ tourId: flow.data.tour_id, sheet });
  }
  const pending = requested && snapshot === null;
  const failed = pending && !flow.isFetching && (flow.isError || (fresh && sheet === undefined));
  return {
    tourId: snapshot?.tourId,
    sheet: snapshot?.sheet,
    loading: pending && !failed,
    failed,
    open: () => {
      setSnapshot(null);
      setRequestedAt(Date.now());
      // A cached flow would show at once; read it again first.
      if (flow.data !== undefined) void flow.refetch();
    },
    retry: () => void flow.refetch(),
    close: () => {
      setRequestedAt(0);
      setSnapshot(null);
    },
  };
}
