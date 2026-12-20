import { Button } from "@/components/ui/button";
import { useHistoryImportPolicy, useHistoryImportSources } from "@/hooks/queries/history-import";
import { useT } from "@/i18n";

/** Where watch services (Simkl, MDBList and the like) are connected. */
const WATCH_PROVIDERS_ROUTE = "/settings/watch-providers";
/** The import page, when the server names no route. */
const HISTORY_IMPORT_ROUTE = "/settings/history-import";

/**
 * Step 2 of the introduction, Bring your watch history. The sheet shows it
 * only when the compact flow offers the `watch_history` action, and renders
 * the sheet's own Not now and Start watching under it.
 */
export interface WatchHistoryStepProps {
  /** The web route the `watch_history` action names, if any. */
  route?: string;
  /** A write is under way; controls should be disabled. */
  busy: boolean;
  /**
   * The person brought their history in (or started to). Records the
   * `watch_history` task as answered. With `leave`, the introduction then
   * ends (progress completed) and the app goes to that route; without it,
   * the next step shows, or the introduction ends when this was the last.
   */
  onAnswered: (options?: { leave?: string }) => void;
  /** The same as the sheet's Not now on this step. */
  onNotNow: () => void;
  /** The same as the sheet's Start watching on this step. */
  onStartWatching: () => void;
}

/**
 * Says what this profile may import from and leads to where it does it. The
 * server offers the step only when something is left to import from, so a
 * failed policy read still shows the step and its action.
 *
 * Servers (an admin's sources, or the person's own Plex, Emby or Jellyfin)
 * are imported on the import page; watch services are connected on Watch
 * Providers. The step leads to the import page when any server is
 * available, and to Watch Providers when only watch services are, and lists
 * only what that page offers.
 */
export function WatchHistoryStep({ route, busy, onAnswered }: WatchHistoryStepProps) {
  const t = useT();
  const policy = useHistoryImportPolicy(true).data;
  const sources = useHistoryImportSources(policy?.admin_sources_allowed === true).data;

  const servers: string[] = [];
  if (policy?.admin_sources_allowed) {
    servers.push(...(sources ?? []).map((source) => source.name));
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
      <h3 className="text-base font-semibold">{t("web.onboarding.sheet.watchHistory.title")}</h3>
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
      <Button disabled={busy} onClick={() => onAnswered({ leave: destination })}>
        {t("web.onboarding.sheet.watchHistory.import")}
      </Button>
    </div>
  );
}
