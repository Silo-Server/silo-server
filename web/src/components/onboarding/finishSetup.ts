import type { OnboardingState, OnboardingTask } from "@/api/v2/onboarding";

/** The tip the card writes when it is dismissed after an interrupted introduction. */
export const FINISH_SETUP_TIP = "tip.finish_setup";

/**
 * Why Home offers "Finish setting up", or null. An introduction left without
 * an answer (shown, then neither finished nor skipped) offers it until the
 * card is dismissed; an explicit Skip never does. Playback preferences a TV
 * deferred offer it once on the next Home, whatever the introduction did.
 */
export function finishSetupReason(
  state: Pick<OnboardingState, "done" | "last_step"> | undefined,
  tasks: OnboardingTask[] | undefined,
): "interrupted" | "deferred" | null {
  if (!state || !tasks) return null;
  const preferences = tasks.find((task) => task.id === "playback_preferences");
  if (!state.done && state.last_step) {
    const dismissed = tasks.some((task) => task.id === FINISH_SETUP_TIP && task.surface === "web");
    // An answer given elsewhere already covers what the card would ask.
    if (!dismissed && preferences?.state !== "answered") return "interrupted";
  }
  if (state.done && preferences?.state === "deferred") return "deferred";
  return null;
}
