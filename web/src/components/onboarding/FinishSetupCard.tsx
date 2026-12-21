import { Suspense, useState } from "react";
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
import { closeVisitPrompt, usePlaybackActive, useVisitPrompt } from "@/lib/onboardingPrompts";
import { closedIntroSteps, FINISH_SETUP_TIP, finishSetupReason } from "./finishSetup";
import { LazyIntroSheet, reloadIntroSheet } from "./introSheetChunk";
import { useCompactIntroduction } from "./useCompactIntroduction";

const PROMPT_ID = "finish_setup";

/** The one-time Home card that resumes an unfinished introduction. */
export function FinishSetupCard() {
  const { profile } = useCurrentProfile();
  const capabilities = useOnboardingCapabilities({ enabled: profile !== null });
  const supported = capabilities.data?.compact_flow === true && capabilities.data.tasks === true;
  const state = useOnboardingState({ enabled: supported });
  const tasks = useOnboardingTasks({ enabled: supported });
  const writeTask = useWriteOnboardingTask();
  const intro = useCompactIntroduction();
  const [attempt, setAttempt] = useState(0);

  const reason = supported ? finishSetupReason(state.data, tasks.data) : null;
  const shown = useVisitPrompt(profile?.id ?? "", PROMPT_ID, reason !== null);

  // Retire whatever earned the card; a failed write shows it again next visit.
  const retire = () => {
    if (reason === "interrupted") writeTask.mutate({ id: FINISH_SETUP_TIP, state: "dismissed" });
    if (reason === "deferred") writeTask.mutate({ id: "playback_preferences", state: "dismissed" });
  };
  // Closed for the rest of the visit, even if this card remounts before the
  // server records it; the slot stays taken.
  const close = () => {
    intro.close();
    closeVisitPrompt(profile?.id ?? "", PROMPT_ID);
  };

  // Eligibility decides only whether the card appears. A sheet the person
  // opened from it stays until they close it, even if a task refresh (an
  // answer from another device) makes the card ineligible meanwhile.
  const opened = intro.sheet !== undefined || intro.loading || intro.failed;
  // The playback guard applies on its own: an opened sheet or card hides
  // while a video or audiobook is loaded, without unmounting, and comes back
  // with its choices when playback stops.
  const playing = usePlaybackActive();
  if (!shown && !opened) return null;
  const card = (status: "idle" | "loading" | "failed", onRetry?: () => void) => (
    <SetupCard
      hidden={playing}
      status={status}
      onOpen={intro.open}
      onRetry={onRetry ?? intro.retry}
      onDismiss={() => {
        close();
        retire();
      }}
    />
  );
  if (!intro.sheet || !intro.tourId) {
    return card(intro.failed ? "failed" : intro.loading ? "loading" : "idle");
  }
  // The card stands in while the sheet's code loads, and offers a retry if
  // it can't, so a failed download never leaves the person with nothing.
  return (
    <LocalErrorBoundary
      key={attempt}
      fallback={card("failed", () => {
        reloadIntroSheet();
        setAttempt(attempt + 1);
      })}
    >
      <Suspense fallback={card("loading")}>
        <LazyIntroSheet
          tourId={intro.tourId}
          sheet={intro.sheet}
          mode={state.data?.done ? "replay" : "resume"}
          tasks={supported}
          // Resume at the first step not yet answered or dismissed.
          closedSteps={closedIntroSteps(tasks.data)}
          onSkip={retire}
          onClose={close}
          suspended={playing}
        />
      </Suspense>
    </LocalErrorBoundary>
  );
}

function SetupCard({
  hidden,
  status,
  onOpen,
  onRetry,
  onDismiss,
}: {
  hidden: boolean;
  status: "idle" | "loading" | "failed";
  onOpen: () => void;
  onRetry: () => void;
  onDismiss: () => void;
}) {
  const t = useT();
  return (
    <section
      hidden={hidden}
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
          {status === "failed" ? (
            <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
              {t("web.onboarding.sheet.loadFailed")}
              <Button size="sm" variant="outline" onClick={onRetry}>
                {t("common.tryAgain")}
              </Button>
            </div>
          ) : (
            <Button
              size="sm"
              disabled={status === "loading"}
              aria-busy={status === "loading"}
              onClick={onOpen}
            >
              {t("web.onboarding.finishSetup.action")}
            </Button>
          )}
        </div>
        <Button
          variant="ghost"
          size="icon"
          aria-label={t("web.onboarding.finishSetup.dismiss")}
          onClick={onDismiss}
        >
          <X className="size-4" aria-hidden="true" />
        </Button>
      </div>
    </section>
  );
}
