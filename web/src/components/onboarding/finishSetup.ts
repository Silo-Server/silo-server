import type { OnboardingState, OnboardingTask } from "@/api/v2/onboarding";

/** The tip the card writes when it is dismissed after an interrupted introduction. */
export const FINISH_SETUP_TIP = "tip.finish_setup";

/**
 * Why Home offers "Finish setting up", or null. An introduction left without
 * an answer (shown, then neither finished nor skipped) offers it until the
 * card is dismissed. Playback preferences a TV deferred offer it once on the
 * next Home after a finished introduction. After an explicit Skip it never
 * shows: Settings → Getting started is the way back.
 */
export function finishSetupReason(
  state: Pick<OnboardingState, "done" | "last_step" | "skipped_at"> | undefined,
  tasks: OnboardingTask[] | undefined,
): "interrupted" | "deferred" | null {
  if (!state || !tasks || state.skipped_at) return null;
  const preferences = tasks.find((task) => task.id === "playback_preferences");
  if (!state.done && state.last_step) {
    const dismissed = tasks.some((task) => task.id === FINISH_SETUP_TIP && task.surface === "web");
    // An answer given elsewhere already covers what the card would ask.
    if (!dismissed && preferences?.state !== "answered") return "interrupted";
  }
  if (state.done && preferences?.state === "deferred") return "deferred";
  return null;
}
