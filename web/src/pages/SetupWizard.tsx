import type { ReactNode } from "react";
import { Navigate, useSearchParams } from "react-router";

import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useAdminMessages, useT } from "@/i18n";

import { AccountScreen, CreateProfileScreen } from "./setup/AccountScreen";
import { ChoicesScreen } from "./setup/ChoicesScreen";
import { MediaScreen } from "./setup/MediaScreen";
import { ReadyScreen } from "./setup/ReadyScreen";
import { SetupProblem } from "./setup/SetupFrame";
import { useSetupProfile } from "./setup/useSetupProfile";

function Loading() {
  const t = useT();
  return (
    <div role="status" className="text-muted-foreground p-8 text-sm">
      {t("web.ui.loading")}
    </div>
  );
}

/**
 * Lets the account's main profile through, and settles everything that stands
 * in the way of having one: no session, another role, no profile, a PIN.
 */
function SetupAdmin({ children }: { children: ReactNode }) {
  const t = useT();
  const { user } = useAuth();
  const profile = useSetupProfile();
  if (user && user.role !== "admin") return <Navigate to="/profiles" replace />;
  switch (profile.state) {
    case "loading":
      return <Loading />;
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
      return <Navigate to="/profiles?redirect=%2Fsetup" replace />;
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
  if (!settings.data) return <Loading />;
  if (settings.data["setup.completed"] === "true") return <Navigate to="/setup/ready" replace />;

  if (params.get("step") === "choices") {
    return <ChoicesScreen onBack={() => setParams({})} />;
  }
  return <MediaScreen onDone={() => setParams({ step: "choices" })} />;
}

export default function SetupWizard({ ready = false }: { ready?: boolean }) {
  const { user, loading, setupLoading, setupRequired } = useAuth();
  const t = useT();
  useDocumentTitle(t("web.setup.wizard.documentTitle"));
  // The screens reuse admin settings and library text.
  const messagesReady = useAdminMessages();

  if (loading || setupLoading || !messagesReady) return <Loading />;
  if (!user) return setupRequired ? <AccountScreen /> : <Navigate to="/login" replace />;
  return <SetupAdmin>{ready ? <ReadyScreen /> : <SetupSteps />}</SetupAdmin>;
}
