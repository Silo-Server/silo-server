import type { Ref } from "react";
import { Button } from "@/components/ui/button";
import { useHistoryImportPolicy, useHistoryImportSources } from "@/hooks/queries/history-import";
import { useT, type MessageKey } from "@/i18n";

/** Where watch services (Simkl, MDBList and the like) are connected. */
const WATCH_PROVIDERS_ROUTE = "/settings/watch-providers";
/** The import page, when the server names no route. */
const HISTORY_IMPORT_ROUTE = "/settings/history-import";
/**
 * The admin's source types a person can import from on their own. A
 * Jellyfin source has no personal path, so the server's offer doesn't count
 * it and the step doesn't list it.
 */
const PERSONAL_SOURCE_TYPES = new Set(["emby", "plex"]);

/**
 * Step 2 of the introduction, Bring your watch history. The sheet shows it
 * only when the compact flow offers the `watch_history` action. The sheet
 * renders the step's heading (WATCH_HISTORY_STEP_TITLE), its Not now and its
 * Start watching; the step renders its body and its own main action.
 */
export interface WatchHistoryStepProps {
  /** The web route the `watch_history` action names, if any. */
  route?: string;
  /** A write is under way, or the step just appeared: keep controls disabled. */
  busy: boolean;
  /** Put on the step's main action, which takes focus when the step shows. */
  primaryRef: Ref<HTMLButtonElement>;
  /**
   * Leave the introduction for the import: it ends (progress completed) and
   * the app goes to `route`. It records no task; history import records
   * `watch_history` answered when an import actually starts.
   */
  onLeaveForImport: (route: string) => void;
}

/** The step's heading, which the sheet shows. */
export const WATCH_HISTORY_STEP_TITLE: MessageKey | null =
  "web.onboarding.sheet.watchHistory.title";

/**
 * Says what this profile may import from and leads to where it does it. The
 * server offers the step only when something is left to import from, so a
 * failed policy read still shows the step and its action.
 *
 * Servers (an admin's Emby or Plex source, or the person's own Plex, Emby or
 * Jellyfin) are imported on the import page; watch services are connected on
 * Watch Providers. The step leads to the import page when any server is
 * available, and to Watch Providers when only watch services are, and lists
 * only what that page offers.
 */
export function WatchHistoryStep({
  route,
  busy,
  primaryRef,
  onLeaveForImport,
}: WatchHistoryStepProps) {
  const t = useT();
  const policy = useHistoryImportPolicy(true).data;
  const sources = useHistoryImportSources(policy?.admin_sources_allowed === true).data;

  const servers: string[] = [];
  if (policy?.admin_sources_allowed) {
    servers.push(
      ...(sources ?? [])
        .filter((source) => PERSONAL_SOURCE_TYPES.has(source.source_type))
        .map((source) => source.name),
    );
  }
  if (policy?.own_servers_allowed) {
    servers.push(t("web.onboarding.sheet.watchHistory.ownServers"));
  }
  const services = (policy?.watch_providers ?? [])
    .filter((provider) => provider.allowed)
    .map((provider) => provider.display_name);
  const onlyServices = policy !== undefined && servers.length === 0 && services.length > 0;
  const listed = onlyServices ? services : servers;
  const destination = onlyServices ? WATCH_PROVIDERS_ROUTE : (route ?? HISTORY_IMPORT_ROUTE);

  return (
    <div className="mt-2.5 space-y-3">
      <p className="text-muted-foreground text-sm leading-relaxed">
        {t("web.onboarding.sheet.watchHistory.description")}
      </p>
      {listed.length > 0 ? (
        <div>
          <p className="text-sm font-medium">
            {t("web.onboarding.sheet.watchHistory.sourcesLabel")}
          </p>
          <ul className="text-muted-foreground mt-1 list-disc space-y-0.5 ps-5 text-sm">
            {listed.map((name) => (
              <li key={name}>{name}</li>
            ))}
          </ul>
        </div>
      ) : null}
      <Button ref={primaryRef} disabled={busy} onClick={() => onLeaveForImport(destination)}>
        {t("web.onboarding.sheet.watchHistory.import")}
      </Button>
    </div>
  );
}
