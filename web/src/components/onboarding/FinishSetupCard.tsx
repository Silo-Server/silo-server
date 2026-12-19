import { lazy, Suspense, useState } from "react";
import { Sparkles, X } from "lucide-react";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import {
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
import { useCompactIntroduction } from "./useCompactIntroduction";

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
  const intro = useCompactIntroduction();

  const reason = supported ? finishSetupReason(state.data, tasks.data) : null;
  const shown = useVisitPrompt("finish_setup", reason !== null && !closed);
  // The card stays until the sheet can show, so a slow or failed load leaves
  // something to wait on or retry instead of nothing at all.
  const sheetReady = intro.sheet !== undefined;

  // Retire whatever earned the card; a failed write shows it again next visit.
  const retire = () => {
    if (reason === "interrupted") writeTask.mutate({ id: FINISH_SETUP_TIP, state: "dismissed" });
    if (reason === "deferred") writeTask.mutate({ id: "playback_preferences", state: "dismissed" });
  };

  if (!shown && !sheetReady) return null;
  return (
    <>
      {shown && !sheetReady ? (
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
              {intro.failed ? (
                <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
                  {t("web.onboarding.sheet.loadFailed")}
                  <Button size="sm" variant="outline" onClick={intro.retry}>
                    {t("common.tryAgain")}
                  </Button>
                </div>
              ) : (
                <Button
                  size="sm"
                  disabled={intro.loading}
                  aria-busy={intro.loading}
                  onClick={intro.open}
                >
                  {t("web.onboarding.finishSetup.action")}
                </Button>
              )}
            </div>
            <Button
              variant="ghost"
              size="icon"
              aria-label={t("web.onboarding.finishSetup.dismiss")}
              onClick={() => {
                // Withdraw a pending open too, so the sheet can't follow later.
                intro.close();
                setClosed(true);
                retire();
              }}
            >
              <X className="size-4" aria-hidden="true" />
            </Button>
          </div>
        </section>
      ) : null}
      {intro.sheet && intro.tourId ? (
        <LocalErrorBoundary>
          <Suspense fallback={null}>
            <IntroSheet
              tourId={intro.tourId}
              sheet={intro.sheet}
              mode={state.data?.done ? "replay" : "resume"}
              tasks={supported}
              onSkip={retire}
              onClose={() => {
                intro.close();
                setClosed(true);
              }}
            />
          </Suspense>
        </LocalErrorBoundary>
      ) : null}
    </>
  );
}
