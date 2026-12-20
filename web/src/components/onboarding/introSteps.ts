import type { OnboardingStep } from "@/api/v2/onboarding";

/** The introduction's steps, in order; each is also its task's ID. */
export type IntroStepId = "playback_preferences" | "watch_history" | "favorites";

/** The steps the sheet offers, in the order C2 sets. */
export function introSteps(sheet: OnboardingStep): IntroStepId[] {
  const steps: IntroStepId[] = [];
  if ((sheet.settings ?? []).length > 0) steps.push("playback_preferences");
  for (const id of ["watch_history", "favorites"] as const) {
    if (sheet.actions?.some((action) => action.id === id)) steps.push(id);
  }
  return steps;
}
