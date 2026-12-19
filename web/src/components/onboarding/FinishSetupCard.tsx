import { lazy, Suspense, useState } from "react";
import { Sparkles, X } from "lucide-react";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import {
  useCompactOnboardingFlow,
  useOnboardingCapabilities,
  useOnboardingState,
  useOnboardingTasks,
  useWriteOnboardingTask,
} from "@/hooks/queries/onboarding";
import { Button } from "@/components/ui/button";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { useT } from "@/i18n";
import { useVisitPrompt } from "@/lib/onboardingPrompts";
import { FINISH_SETUP_TIP, finishSetupReason } from "./finishSetup";

const IntroSheet = lazy(() =>
  import("./IntroSheet").then((module) => ({ default: module.IntroSheet })),
);

/** The one-time Home card that resumes an unfinished introduction. */
export function FinishSetupCard() {
  const t = useT();
  const { profile } = useCurrentProfile();
  const capabilities = useOnboardingCapabilities({ enabled: profile !== null });
  const supported = capabilities.data?.compact_flow === true && capabilities.data.tasks === true;
  const state = useOnboardingState({ enabled: supported });
  const tasks = useOnboardingTasks({ enabled: supported });
  const writeTask = useWriteOnboardingTask();
  const [closed, setClosed] = useState(false);
  const [sheetOpen, setSheetOpen] = useState(false);

  const reason = supported ? finishSetupReason(state.data, tasks.data) : null;
  const shown = useVisitPrompt("finish_setup", reason !== null && !closed);
  const flow = useCompactOnboardingFlow({ enabled: sheetOpen });
  const sheet = flow.data?.steps.find((step) => step.kind === "sheet");

  // Retire whatever earned the card; a failed write shows it again next visit.
  const retire = () => {
    if (reason === "interrupted") writeTask.mutate({ id: FINISH_SETUP_TIP, state: "dismissed" });
    if (reason === "deferred") writeTask.mutate({ id: "playback_preferences", state: "dismissed" });
  };

  if (!shown && !sheetOpen) return null;
  return (
    <>
      {shown && !sheetOpen ? (
        <section
          aria-labelledby="finish-setup-title"
          className="page-shell"
          data-testid="finish-setup-card"
        >
          <div className="surface-panel flex items-start gap-4 rounded-2xl border-0 p-5">
            <div className="bg-primary/10 text-primary grid size-10 shrink-0 place-items-center rounded-full">
              <Sparkles className="size-5" aria-hidden="true" />
            </div>
            <div className="min-w-0 flex-1 space-y-3">
              <div>
                <h2 id="finish-setup-title" className="text-base font-semibold">
                  {t("web.onboarding.finishSetup.title")}
                </h2>
                <p className="text-muted-foreground mt-1 text-sm">
                  {t("web.onboarding.finishSetup.body")}
                </p>
              </div>
              <Button size="sm" onClick={() => setSheetOpen(true)}>
                {t("web.onboarding.finishSetup.action")}
              </Button>
            </div>
            <Button
              variant="ghost"
              size="icon"
              aria-label={t("web.onboarding.finishSetup.dismiss")}
              onClick={() => {
                setClosed(true);
                retire();
              }}
            >
              <X className="size-4" aria-hidden="true" />
            </Button>
          </div>
        </section>
      ) : null}
      {sheetOpen && flow.data && sheet ? (
        <LocalErrorBoundary>
          <Suspense fallback={null}>
            <IntroSheet
              tourId={flow.data.tour_id}
              sheet={sheet}
              mode={state.data?.done ? "replay" : "resume"}
              onSkip={retire}
              onClose={() => {
                setSheetOpen(false);
                setClosed(true);
              }}
            />
          </Suspense>
        </LocalErrorBoundary>
      ) : null}
    </>
  );
}
