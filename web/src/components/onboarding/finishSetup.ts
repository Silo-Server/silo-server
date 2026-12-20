import type { OnboardingState, OnboardingTask } from "@/api/v2/onboarding";

/** The tip the card writes when it is dismissed after an interrupted introduction. */
export const FINISH_SETUP_TIP = "tip.finish_setup";

/**
 * Why Home offers "Finish setting up", or null. An introduction left without
 * an answer (shown, then neither finished nor skipped) offers it until the
 * card is dismissed, whatever its tasks say: the person may have answered the
 * first step and left on a later one. Playback preferences a TV deferred
 * offer it once on the next Home after a finished introduction. After an
 * explicit Skip it never shows: Settings → Getting started is the way back.
 */
export function finishSetupReason(
  state: Pick<OnboardingState, "done" | "last_step" | "skipped_at"> | undefined,
  tasks: OnboardingTask[] | undefined,
): "interrupted" | "deferred" | null {
  if (!state || !tasks || state.skipped_at) return null;
  if (!state.done && state.last_step) {
    const dismissed = tasks.some((task) => task.id === FINISH_SETUP_TIP && task.surface === "web");
    if (!dismissed) return "interrupted";
  }
  const preferences = tasks.find((task) => task.id === "playback_preferences");
  if (state.done && preferences?.state === "deferred") return "deferred";
  return null;
}

/** The introduction steps an interrupted one has already closed, by task ID. */
export function closedIntroSteps(tasks: OnboardingTask[] | undefined): string[] {
  return (tasks ?? [])
    .filter((task) => task.state === "answered" || task.state === "dismissed")
    .map((task) => task.id);
}
