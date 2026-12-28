import { useState, type ReactNode } from "react";
import { Navigate, useLocation, useSearchParams } from "react-router";

import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { useAdminMessages, useT } from "@/i18n";
import { guardRedirectTarget } from "@/lib/authRedirect";

import { AccountScreen, CreateProfileScreen } from "./setup/AccountScreen";
import { AIScreen } from "./setup/AIScreen";
import { ChoicesScreen } from "./setup/ChoicesScreen";
import { MediaScreen } from "./setup/MediaScreen";
import { QUESTION_KEYS } from "./setup/questionKeys";
import { ReadyScreen } from "./setup/ReadyScreen";
import { SetupLoading, SetupProblem } from "./setup/SetupFrame";
import { OffStage, SetupStage } from "./setup/SetupStage";
import { useSetupProfile } from "./setup/useSetupProfile";

/**
 * Lets the account's main profile through, and settles everything that stands
 * in the way of having one: a failed read, no profile, a PIN.
 */
function SetupAdmin({ children }: { children: ReactNode }) {
  const t = useT();
  const location = useLocation();
  const profile = useSetupProfile();
  switch (profile.state) {
    case "loading":
      return <SetupLoading />;
    case "error":
      return (
        <SetupProblem
          step="account"
          title={t("web.setup.account.profileLoadFailedTitle")}
          body={t("web.setup.account.profileLoadFailedLede")}
          onRetry={profile.retry}
        />
      );
    case "missing":
      return <CreateProfileScreen onCreated={profile.retry} />;
    case "locked":
      // The picker owns PIN entry; it comes back here afterwards.
      return <Navigate to={guardRedirectTarget("/profiles", location)} replace />;
    case "ready":
      return children;
  }
}

/**
 * Where setup is comes from the server: an account or none, and whether
 * setup.completed was saved. The address holds which signed-in screen shows, so
 * a reload and the Back button both work.
 */
function SetupSteps() {
  const t = useT();
  const settings = useAdminServerSettings();
  const [params, setParams] = useSearchParams();
  // The questions are saved together at the end, so one form holds them all.
  const [questionsOpened, setQuestionsOpened] = useState(false);
  const [choicesMade, setChoicesMade] = useState(false);
  const [finishing, setFinishing] = useState(false);

  // A failed read must not reopen a finished setup, or hide an open one.
  if (settings.isError && !settings.data) {
    return (
      <SetupProblem
        step="media"
        title={t("web.setup.choices.loadFailed")}
        onRetry={() => void settings.refetch()}
      />
    );
  }
  if (!settings.data) return <SetupLoading />;
  if (settings.data["setup.completed"] === "true") return <Navigate to="/setup/ready" replace />;

  // The browser's Back takes effect once the answers on their way are settled:
  // a screen that could still be changed would show what isn't being saved.
  const step = finishing ? "ai" : params.get("step");
  const onQuestions = step === "choices" || step === "ai";
  if (onQuestions && !questionsOpened) setQuestionsOpened(true);
  // A reload on the last step loses the answers before it; ask them again.
  const onAI = step === "ai" && choicesMade;
  return (
    <>
      {onQuestions ? null : <MediaScreen onDone={() => setParams({ step: "choices" })} />}
      {/* Stays mounted behind Media, so going back to check a folder doesn't
          turn a switch the admin turned off on again. */}
      {onQuestions || questionsOpened ? (
        <Questions
          on={onAI ? "ai" : onQuestions ? "choices" : null}
          onLeave={() => setParams({})}
          onChoicesMade={() => {
            setChoicesMade(true);
            setParams({ step: "ai" });
          }}
          onBackToChoices={() => setParams({ step: "choices" })}
          onFinishing={setFinishing}
        />
      ) : null}
    </>
  );
}

/** The two screens of questions, on one form that the second of them saves. */
function Questions({
  on,
  onLeave,
  onChoicesMade,
  onBackToChoices,
  onFinishing,
}: {
  on: "choices" | "ai" | null;
  onLeave: () => void;
  onChoicesMade: () => void;
  onBackToChoices: () => void;
  onFinishing: (finishing: boolean) => void;
}) {
  const form = useSettingsForm({ keys: QUESTION_KEYS });
  const [aiOpened, setAIOpened] = useState(false);
  if (on === "ai" && !aiOpened) setAIOpened(true);
  return (
    <>
      <OffStage hidden={on !== "choices"}>
        <ChoicesScreen form={form} onBack={onLeave} onDone={onChoicesMade} />
      </OffStage>
      {aiOpened ? (
        <OffStage hidden={on !== "ai"}>
          <AIScreen form={form} onBack={onBackToChoices} onFinishing={onFinishing} />
        </OffStage>
      ) : null}
    </>
  );
}

function SetupScreen({ ready }: { ready: boolean }) {
  const { user, loading, setupLoading, setupRequired } = useAuth();
  const location = useLocation();
  const t = useT();
  useDocumentTitle(t("web.setup.wizard.documentTitle"));
  // The screens reuse admin settings and library text.
  const messagesReady = useAdminMessages();

  if (loading || setupLoading || !messagesReady) return <SetupLoading />;
  if (!user) {
    if (setupRequired) return <AccountScreen />;
    return <Navigate to={guardRedirectTarget("/login", location)} replace />;
  }
  // Before SetupAdmin, which moves to the main profile: someone else on the
  // account must not be moved there by opening this address.
  if (user.role !== "admin") return <Navigate to="/profiles" replace />;
  return <SetupAdmin>{ready ? <ReadyScreen /> : <SetupSteps />}</SetupAdmin>;
}

export default function SetupWizard({ ready = false }: { ready?: boolean }) {
  return (
    <SetupStage>
      <SetupScreen ready={ready} />
    </SetupStage>
  );
}
