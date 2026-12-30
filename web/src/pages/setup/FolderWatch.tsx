import { Check, Loader2 } from "lucide-react";
import type { ReactNode } from "react";

import type { LibrarySettingsController } from "@/components/admin/libraries/useLibrarySettings";
import { Button } from "@/components/ui/button";
import { useLibraryRealtimeMonitoring } from "@/hooks/queries/admin/libraries";
import { useT } from "@/i18n";
import { SETTINGS_BUTTON } from "@/pages/admin-settings/SettingField";

import { Choice } from "./Choice";
import type { FolderWatchResult } from "./watchResult";
import { LtrPath } from "./LtrPath";
import { useFolderTry, useFolderWatch } from "./useFolderWatch";

/** The switch that keeps a library up to date by itself, and whether it can work here. */
export function FolderWatch({
  id,
  settings,
  paths,
}: {
  id: string;
  settings: LibrarySettingsController;
  paths: string[];
}) {
  const t = useT();
  const { data: status } = useLibraryRealtimeMonitoring();
  // Set by the deployment or by an admin; setup leaves it alone.
  const serverOff = status?.server_enabled === false;
  const on = settings.realtimeMonitoring && !serverOff;
  const result = useFolderWatch(paths, on);

  let footer: ReactNode = null;
  if (serverOff) {
    footer = t("web.admin.common.libraryEditor.monitoringState.serverDisabled");
  } else if (!on) {
    footer = t("web.setup.watch.off");
  } else if (result.state !== "none" && result.state !== "unknown") {
    // Trying one folder says nothing about others chosen since.
    footer = <WatchResult key={paths.join("\n")} result={result} />;
  }

  return (
    <Choice
      id={`${id}-watch`}
      label={t("web.setup.watch.title")}
      checked={on}
      disabled={serverOff}
      onChange={settings.setRealtimeMonitoring}
      footer={footer ? <div className="setup-watch">{footer}</div> : null}
    >
      <p>{t("web.setup.watch.description")}</p>
    </Choice>
  );
}

function WatchResult({ result }: { result: FolderWatchResult }) {
  const t = useT();
  const { attempt, start, stop } = useFolderTry();

  if (attempt.state !== "idle") {
    const path = <LtrPath path={attempt.path} />;
    if (attempt.state === "waiting") {
      return (
        <div role="status" className="setup-watch-try">
          <Loader2 className="size-4 animate-spin" aria-hidden="true" />
          <div className="min-w-0 flex-1">
            <p className="text-foreground font-medium">{t("web.setup.watch.tryTitle", { path })}</p>
            <p>{t("web.setup.watch.tryBody")}</p>
          </div>
          <Button
            type="button"
            size="sm"
            variant="ghost"
            className={SETTINGS_BUTTON}
            onClick={stop}
          >
            {t("common.cancel")}
          </Button>
        </div>
      );
    }
    if (attempt.state === "works") {
      return (
        <p role="status" className="setup-watch-line" data-tone="good">
          <Check className="size-4" aria-hidden="true" />
          <span>{t("web.setup.watch.works", { path })}</span>
        </p>
      );
    }
    return (
      <div role="status" className="setup-watch-problem">
        <p className="text-warning">
          {attempt.state === "failed"
            ? t("web.setup.watch.tryFailed")
            : t("web.setup.watch.noChange", { path })}
        </p>
        {attempt.state === "no_change" ? <p>{t("web.setup.watch.fallback")}</p> : null}
        <TryButton label={t("web.setup.watch.tryAgain")} onClick={() => start(attempt.path)} />
      </div>
    );
  }

  if (result.state === "checking") {
    return (
      <p role="status" className="setup-watch-line">
        <Loader2 className="size-4 animate-spin" aria-hidden="true" />
        <span>{t("web.setup.watch.checking")}</span>
      </p>
    );
  }
  if (result.state === "ready") {
    return (
      <div role="status" className="setup-watch-problem">
        <p className="setup-watch-line" data-tone="good">
          <Check className="size-4" aria-hidden="true" />
          <span>{t("web.setup.watch.ready")}</span>
        </p>
        <TryButton label={t("web.setup.watch.try")} onClick={() => start(result.path)} />
      </div>
    );
  }
  if (result.state === "none" || result.state === "unknown") return null;

  const path = <LtrPath path={result.path} />;
  const { filesystem } = result;
  if (result.state === "unsure") {
    return (
      <div role="status" className="setup-watch-problem">
        <p>{t("web.setup.watch.unsure", { path, filesystem })}</p>
        <TryButton label={t("web.setup.watch.try")} onClick={() => start(result.path)} />
      </div>
    );
  }
  return (
    <div role="status" className="setup-watch-problem">
      <p className="text-warning">
        {result.state === "network"
          ? t("web.setup.watch.network", { path, filesystem })
          : t(result.state === "limit" ? "web.setup.watch.limit" : "web.setup.watch.failed", {
              path,
            })}
      </p>
      <p>{t("web.setup.watch.fallback")}</p>
    </div>
  );
}

function TryButton({ label, onClick }: { label: string; onClick: () => void }) {
  return (
    <Button type="button" size="sm" variant="outline" className={SETTINGS_BUTTON} onClick={onClick}>
      {label}
    </Button>
  );
}
