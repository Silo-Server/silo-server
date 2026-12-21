import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import {
  useOnboardingCapabilities,
  useOnboardingTasks,
  useWriteOnboardingTask,
} from "@/hooks/queries/onboarding";
import { closeVisitPrompt, useVisitPrompt } from "@/lib/onboardingPrompts";

/**
 * An in-context tip, remembered per profile on the web as the task
 * `tip.<name>`. It shows while `eligible`, at most one prompt per visit
 * (see onboardingPrompts), and never again once the profile used or
 * dismissed it on the web. Servers without onboarding tasks show no tips.
 *
 * To add a tip: pick a new lowercase name, call this hook where the tip
 * belongs with the condition under which it helps, render it with
 * OnboardingTip, call `use()` when the person does what it suggests and
 * `dismiss()` from its close button, and add its strings under
 * `web.onboarding.tips.<name>.*`. The server needs no change. Keep a tip
 * inline: never in a dialog, and never on the player.
 */
export function useOnboardingTip(name: string, eligible: boolean) {
  const id = `tip.${name}`;
  const { profile } = useCurrentProfile();
  const capabilities = useOnboardingCapabilities({ enabled: profile !== null });
  const supported = capabilities.data?.tasks === true;
  const tasks = useOnboardingTasks({ enabled: supported });
  const writeTask = useWriteOnboardingTask();
  const retired = tasks.data?.some((task) => task.id === id && task.surface === "web") ?? true;
  const show = useVisitPrompt(profile?.id ?? "", id, supported && eligible && !retired);

  // Closed for the whole visit at once; a failed write shows it again only
  // after a reload.
  const close = (state: "answered" | "dismissed") => {
    closeVisitPrompt(profile?.id ?? "", id);
    writeTask.mutate({ id, state });
  };
  return { show, use: () => close("answered"), dismiss: () => close("dismissed") };
}
