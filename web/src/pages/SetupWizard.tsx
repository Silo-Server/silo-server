import { useState, type ReactNode } from "react";
import { Navigate, useLocation, useSearchParams } from "react-router";

import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useAdminMessages, useT } from "@/i18n";
import { guardRedirectTarget } from "@/lib/authRedirect";

import { AccountScreen, CreateProfileScreen } from "./setup/AccountScreen";
import { ChoicesScreen } from "./setup/ChoicesScreen";
import { MediaScreen } from "./setup/MediaScreen";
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
 * setup.completed was saved. The one step in the address is the second of the
 * two signed-in screens, so a reload and the Back button both work.
 */
function SetupSteps() {
  const t = useT();
  const settings = useAdminServerSettings();
  const [params, setParams] = useSearchParams();
  const [choicesOpened, setChoicesOpened] = useState(false);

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

  const onChoices = params.get("step") === "choices";
  if (onChoices && !choicesOpened) setChoicesOpened(true);
  return (
    <>
      {onChoices ? null : <MediaScreen onDone={() => setParams({ step: "choices" })} />}
      {/* Stays mounted behind Media, so going back to check a folder doesn't
          turn a switch the admin turned off on again. */}
      {onChoices || choicesOpened ? (
        <OffStage hidden={!onChoices}>
          <ChoicesScreen onBack={() => setParams({})} />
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
