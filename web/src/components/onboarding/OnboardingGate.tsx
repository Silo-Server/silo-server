import { lazy, Suspense, useEffect, useRef, useState } from "react";
import type { ReactNode } from "react";
import { useAuth } from "@/hooks/useAuth";
import {
  useOnboardingCapabilities,
  useOnboardingFlow,
  useOnboardingState,
} from "@/hooks/queries/onboarding";
import { captureProfileRequestContext } from "@/api/client";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { usePlaybackActive, useVisitPrompt } from "@/lib/onboardingPrompts";
import { useCompactIntroduction } from "./useCompactIntroduction";

// Profiles that have finished onboarding do not need the tour's UI or settings controls.
const TourHost = lazy(() => import("./TourHost").then((module) => ({ default: module.TourHost })));
const IntroSheet = lazy(() =>
  import("./IntroSheet").then((module) => ({ default: module.IntroSheet })),
);

/**
 * Overlays the first-run introduction on Home when the active profile has
 * never completed or skipped it (server-side state, so finishing on the phone
 * silences the web and vice versa). Renders children throughout — the
 * introduction is an overlay, not a route, so nothing behind it unmounts.
 *
 * A server with compact_flow gets the one-sheet introduction, shown only to
 * a profile that has never seen it; an interrupted one gets the Home card
 * (FinishSetupCard) instead. Older servers keep the multi-step tour.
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
  const { profile } = useAuth();
  const enabled = profile !== null;
  const state = useOnboardingState({ enabled });
  // Only an unfinished introduction needs to know which kind to show.
  const capabilities = useOnboardingCapabilities({
    enabled: enabled && state.data !== undefined && !state.data.done,
  });
  // Sticky per mount: once the tour is dismissed we stop showing it even
  // before the state refetch lands.
  const [dismissed, setDismissed] = useState(false);
  // The sheet records that it was shown, which changes the state it was
  // chosen on; once chosen it stays up until it is answered.
  const [sheetChosen, setSheetChosen] = useState(false);

  const capabilitiesKnown = capabilities.data !== undefined || capabilities.isError;
  const compact = capabilities.data?.compact_flow === true;
  const notDone = enabled && !dismissed && state.data !== undefined && !state.data.done;
  const firstRun = notDone && !state.data?.last_step;
  const wantsSheet = sheetChosen || (capabilitiesKnown && compact && firstRun);
  // The older tour is a modal too; it never covers a loaded player either.
  const playing = usePlaybackActive();
  const showTour = capabilitiesKnown && !compact && notDone && !playing;

  const sheetSlot = useVisitPrompt(profile?.id ?? "", "introduction", wantsSheet && !dismissed);
  if (sheetSlot && !sheetChosen) setSheetChosen(true);
  const showSheet = sheetSlot && !dismissed;

  const flow = useOnboardingFlow({ enabled: showTour });
  // The sheet opens from a read made now (a cached flow may predate a
  // settings change), and keeps that read until it is answered: a background
  // refetch must not unmount it.
  const intro = useCompactIntroduction();
  const opened = useRef(false);
  useEffect(() => {
    if (!showSheet || opened.current) return;
    opened.current = true;
    intro.open();
  }, [showSheet, intro]);

  return (
    <>
      {children}
      {/* Once shown, the sheet stays mounted until answered; playback hides
          it without losing the choices made so far. */}
      {sheetChosen && !dismissed && intro.sheet && intro.tourId && (
        <LocalErrorBoundary>
          <Suspense fallback={null}>
            <IntroSheet
              tourId={intro.tourId}
              sheet={intro.sheet}
              mode="first"
              tasks={capabilities.data?.tasks === true}
              suspended={playing}
              onClose={() => {
                intro.close();
                setDismissed(true);
              }}
            />
          </Suspense>
        </LocalErrorBoundary>
      )}
      {showTour && flow.data && flow.data.steps.length > 0 && (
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
