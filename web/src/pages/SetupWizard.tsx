import { useLayoutEffect, useState, type ReactNode } from "react";
import { Navigate, useLocation, useNavigationType, useSearchParams } from "react-router";

import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { useAdminMessages, useT } from "@/i18n";
import { guardRedirectTarget } from "@/lib/authRedirect";

import { AccountScreen, CreateProfileScreen } from "./setup/AccountScreen";
import { AIScreen } from "./setup/AIScreen";
import { BackupsScreen } from "./setup/BackupsScreen";
import { ChoicesScreen } from "./setup/ChoicesScreen";
import { MediaScreen } from "./setup/MediaScreen";
import { PlaybackScreen } from "./setup/PlaybackScreen";
import { ADDRESS_KEY, LOCAL_ADDRESS_KEY, QUESTION_KEYS } from "./setup/questionKeys";
import { ReadyScreen } from "./setup/ReadyScreen";
import { SetupLoading, SetupProblem } from "./setup/SetupFrame";
import { OffStage, SetupStage } from "./setup/SetupStage";
import { useSetupProfile } from "./setup/useSetupProfile";
import { isOriginAddress, isWebAddress } from "./setup/webAddress";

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

/** The screens of questions after Media, in order. */
const QUESTIONS = ["playback", "choices", "backups", "ai"] as const;
const LAST_QUESTION = QUESTIONS.length - 1;

/**
 * Where setup is comes from the server: an account or none, and whether
 * setup.completed was saved. The address holds which signed-in screen shows, so
 * a reload and the Back button both work.
 */
function SetupSteps() {
  const t = useT();
  const settings = useAdminServerSettings();
  const [params, setParams] = useSearchParams();
  // The furthest question screen opened, or -1 while Media is still the first.
  const [reached, setReached] = useState(-1);
  const [finishing, setFinishing] = useState(false);

  // The app keeps the scroll position while only the query changes, and its
  // buttons are at the bottom. The browser's Back and Forward restore their own.
  const step = params.get("step");
  const moved = useNavigationType() !== "POP";
  useLayoutEffect(() => {
    if (moved) window.scrollTo(0, 0);
  }, [step, moved]);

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

  const asked = QUESTIONS.findIndex((question) => question === step);
  // The browser's Back takes effect once the answers on their way are settled:
  // a screen that could still be changed would show what isn't being saved.
  // A reload on a later screen loses the answers before it; ask them again.
  const current = finishing ? LAST_QUESTION : Math.min(asked, Math.max(reached, 0));
  if (current > reached) setReached(current);

  function goTo(index: number) {
    setReached((furthest) => Math.max(furthest, index));
    const question = QUESTIONS[index];
    // Before the first question is Media, which has no name in the address.
    setParams(question ? { step: question } : {});
  }

  return (
    <>
      {current < 0 ? <MediaScreen onDone={() => goTo(0)} /> : null}
      {/* Stays mounted behind Media, so going back to check a folder doesn't
          turn a switch the admin turned off on again. */}
      {reached >= 0 ? (
        <Questions current={current} reached={reached} onGoTo={goTo} onFinishing={setFinishing} />
      ) : null}
    </>
  );
}

/** The screens of questions, on one form that the last of them saves. */
function Questions({
  current,
  reached,
  onGoTo,
  onFinishing,
}: {
  current: number;
  reached: number;
  onGoTo: (index: number) => void;
  onFinishing: (finishing: boolean) => void;
}) {
  const form = useSettingsForm({ keys: QUESTION_KEYS });
  const [unanswered, setUnanswered] = useState(false);
  // The browser's Forward skips Continue, and with it what Continue checks: the
  // 4K question, which downloads can bring up later, and the addresses.
  const address = form.getValue(ADDRESS_KEY);
  const badAddress = address !== "" && !form.envVar(ADDRESS_KEY) && !isWebAddress(address);
  const localAddress = form.getValue(LOCAL_ADDRESS_KEY);
  const badLocalAddress =
    localAddress !== "" && !form.envVar(LOCAL_ADDRESS_KEY) && !isOriginAddress(localAddress);
  let shownIndex = current;
  if (badAddress || badLocalAddress)
    shownIndex = Math.min(shownIndex, QUESTIONS.indexOf("choices"));
  if (unanswered) shownIndex = Math.min(shownIndex, QUESTIONS.indexOf("playback"));
  return QUESTIONS.slice(0, reached + 1).map((step, index) => {
    const shown = index === shownIndex;
    const moves = { form, onBack: () => onGoTo(index - 1), onDone: () => onGoTo(index + 1) };
    return (
      <OffStage key={step} hidden={!shown}>
        {step === "playback" ? (
          <PlaybackScreen {...moves} shown={shown} onUnanswered={setUnanswered} />
        ) : null}
        {step === "choices" ? <ChoicesScreen {...moves} /> : null}
        {step === "backups" ? <BackupsScreen {...moves} /> : null}
        {step === "ai" ? (
          <AIScreen form={form} onBack={moves.onBack} onFinishing={onFinishing} />
        ) : null}
      </OffStage>
    );
  });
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
