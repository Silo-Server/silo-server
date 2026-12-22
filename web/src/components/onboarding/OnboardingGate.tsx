import { lazy, Suspense, useState } from "react";
import type { ReactNode } from "react";
import { useAuth } from "@/hooks/useAuth";
import { useOnboardingFlow, useOnboardingState } from "@/hooks/queries/onboarding";
import { captureProfileRequestContext } from "@/api/client";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { useContinueInAppOffer } from "@/lib/continueInAppOffer";

// Profiles that have finished onboarding do not need the tour's UI or settings controls.
const TourHost = lazy(() => import("./TourHost").then((module) => ({ default: module.TourHost })));

/**
 * Overlays the first-run tour on Home when the active profile has never
 * completed or skipped it (server-side state, so finishing on the phone
 * silences the web and vice versa). Renders children throughout — the tour
 * is an overlay, not a route, so nothing behind it unmounts.
 */
export function OnboardingGate({ children }: { children: ReactNode }) {
  const authority = captureProfileRequestContext();
  return (
    <ProfileOnboardingGate
      key={`${authority?.serverOrigin}:${authority?.authContextVersion}:${authority?.profileId}`}
    >
      {children}
    </ProfileOnboardingGate>
  );
}
function ProfileOnboardingGate({ children }: { children: ReactNode }) {
  const { profile, user } = useAuth();
  const enabled = profile !== null;
  const state = useOnboardingState({ enabled });
  // Sticky per mount: once the tour is dismissed we stop showing it even
  // before the state refetch lands.
  const [dismissed, setDismissed] = useState(false);

  // "Continue in the Silo App" comes first; the tour follows once it ends.
  const appOffer = useContinueInAppOffer(user?.id).offered;

  const shouldShow =
    enabled && !dismissed && !appOffer && state.data !== undefined && !state.data.done;

  const flow = useOnboardingFlow({ enabled: shouldShow });

  return (
    <>
      {children}
      {shouldShow && flow.data && flow.data.steps.length > 0 && (
        <LocalErrorBoundary>
          <Suspense fallback={null}>
            <TourHost
              key={flow.data.tour_id}
              flow={flow.data}
              resumeStep={
                state.data?.tour_id === flow.data.tour_id ? state.data.last_step : undefined
              }
              onDone={() => setDismissed(true)}
            />
          </Suspense>
        </LocalErrorBoundary>
      )}
    </>
  );
}
