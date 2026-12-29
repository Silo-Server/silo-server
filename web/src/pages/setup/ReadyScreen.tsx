import {
  Bell,
  ChevronRight,
  Captions,
  Cpu,
  DatabaseBackup,
  FolderSync,
  Globe,
  History,
  UserPlus,
  type LucideIcon,
} from "lucide-react";
import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, Navigate } from "react-router";
import { toast } from "sonner";

import type { Library, ScanRun } from "@/api/types";
import { v2 } from "@/api/v2/request";
import { libraryScanProgressPercent } from "@/components/admin/libraries/libraryActivityHelpers";
import { libraryTypeMeta } from "@/components/admin/libraries/libraryTypes";
import { appCodesAvailable } from "@/components/appKeys/appCodeAvailability";
import { OpenInSiloSection } from "@/components/appKeys/OpenInSiloSection";
import { useEventChannel } from "@/components/realtimeEventsContext";
import { Button } from "@/components/ui/button";
import { useAppKeyCapability } from "@/hooks/queries/appKeySession";
import { useAdminBackups } from "@/hooks/queries/admin/backups";
import { useAdminLibraries, useScanLibrary } from "@/hooks/queries/admin/libraries";
import { useActiveScans } from "@/hooks/queries/admin/scans";
import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useHWAccelDetection } from "@/hooks/queries/admin/system";
import { useAuth } from "@/hooks/useAuth";
import { useT, type MessageKey } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { copyTextToClipboard } from "@/lib/clipboard";
import { keyConfirmationNeeded } from "@/pages/admin-backups/backupPresentation";
import { readGraphicsCard, type GraphicsCard } from "@/pages/admin-settings/playbackSettings.utils";

import { POSTERS, PosterWall } from "./PosterWall";
import { ADDRESS_KEY, LOCAL_ADDRESS_KEY } from "./questionKeys";
import { useWatchedLibraries } from "./useFolderWatch";
import { SetupHeading, SetupLoading, SetupPage, SetupProblem } from "./SetupFrame";
import { currentLocation } from "./webAddress";

const REFRESH_MS = 4_000;
// The live channel takes a moment to report the scans adding a library queued.
const SCAN_REPORT_MS = 10_000;
// Matching brings titles and posters after a scan ends. A few minutes, not
// forever: a small library never fills the wall.
const MATCHING_MS = 180_000;

/** Whether `active` holds, or held in the last `ms`; the first render counts. */
function useRecently(active: boolean, ms: number): boolean {
  const [recent, setRecent] = useState(true);
  if (active && !recent) setRecent(true);
  useEffect(() => {
    if (active) return;
    const timer = window.setTimeout(() => setRecent(false), ms);
    return () => window.clearTimeout(timer);
  }, [active, ms]);
  return active || recent;
}

/** Titles that already have artwork; a match can take a while to bring it. */
function withPosters<T extends { poster_url?: string }>(items: T[] | undefined): T[] {
  return (items ?? []).filter((item) => item.poster_url);
}

/**
 * The first titles Silo found, read again while a scan or its matching may add
 * some. Artwork is fetched in the order titles were found, so these get theirs
 * first; the newest ones go without until nearly everything else is done.
 */
function useFirstTitles(enabled: boolean, scanning: boolean) {
  const { profile } = useAuth();
  const matching = useRecently(scanning, MATCHING_MS);
  const query = useQuery({
    queryKey: ["setup", "first-titles", profile?.id],
    queryFn: ({ signal }) =>
      v2("GET /api/v2/catalog", {
        query: { sort: "added_at", limit: POSTERS, skip_total: true, poster_width: 300 },
        signal,
      }),
    enabled,
    refetchInterval: (query) =>
      scanning || (matching && withPosters(query.state.data?.items).length < POSTERS)
        ? REFRESH_MS
        : false,
  });
  return { ...query, matching };
}

export function ReadyScreen() {
  const t = useT();
  const settings = useAdminServerSettings();
  if (settings.data) {
    // Opened by address before setup ended.
    if (settings.data["setup.completed"] !== "true") return <Navigate to="/setup" replace />;
    return <Ready settings={settings.data} />;
  }
  if (settings.isError) {
    return (
      <SetupProblem
        title={t("web.setup.choices.loadFailed")}
        onRetry={() => void settings.refetch()}
      />
    );
  }
  return <SetupLoading />;
}

function Ready({ settings }: { settings: Record<string, string> }) {
  const t = useT();
  useEventChannel("scans");
  const { data: activeScans = [] } = useActiveScans();
  const librariesQuery = useAdminLibraries();
  const libraries = librariesQuery.data ?? [];
  const noLibraries = librariesQuery.data !== undefined && libraries.length === 0;
  const scanning = activeScans.length > 0;
  const waiting = useRecently(scanning, SCAN_REPORT_MS);
  const titles = useFirstTitles(libraries.length > 0, scanning);
  const items = titles.data?.items ?? [];
  const posters = withPosters(items);
  const hasTitles = items.length > 0;

  // Titles are found before their posters come. Until the first one shows,
  // the page still says it is at work.
  const arriving =
    scanning || (posters.length === 0 && (waiting || (hasTitles && titles.matching)));

  let lede: MessageKey | undefined;
  if (noLibraries) lede = "web.setup.ready.ledeNoLibraries";
  else if (arriving && hasTitles && posters.length < items.length) {
    lede = "web.setup.ready.ledeArriving";
  } else if (arriving) lede = "web.setup.ready.ledeScanning";
  else if (hasTitles) lede = "web.setup.ready.ledeDone";
  // Nothing found is only news once the titles were read.
  else if (titles.isSuccess) lede = "web.setup.ready.ledeNothingFound";

  return (
    <SetupPage>
      <div className="setup-ready-top">
        <SetupHeading title={t("web.setup.done.title")} lede={lede ? t(lede) : undefined} />
        <Button asChild size="lg" className="setup-start">
          {noLibraries ? (
            <Link to="/admin/libraries">{t("web.setup.ready.addLibrary")}</Link>
          ) : (
            <Link to="/">{t(hasTitles ? "web.setup.ready.watch" : "web.setup.ready.goHome")}</Link>
          )}
        </Button>
      </div>

      {libraries.length === 0 ? null : <PosterWall items={items} arriving={arriving} />}

      <div className="setup-ready-columns">
        <div className="space-y-10">
          {libraries.length > 0 ? (
            <section aria-labelledby="setup-scans">
              <h2 id="setup-scans" className="setup-subheading">
                {t("web.setup.ready.librariesTitle")}
              </h2>
              <ul className="setup-list">
                {libraries.map((library) => (
                  <LibraryScan
                    key={library.id}
                    library={library}
                    scans={activeScans.filter((scan) => scan.library_id === library.id)}
                  />
                ))}
              </ul>
            </section>
          ) : null}
          <Devices
            publicAddress={settings[ADDRESS_KEY] ?? ""}
            localAddress={settings[LOCAL_ADDRESS_KEY] ?? ""}
          />
        </div>
        <NextSteps settings={settings} libraries={libraries} />
      </div>
    </SetupPage>
  );
}

function LibraryScan({ library, scans }: { library: Library; scans: ScanRun[] }) {
  const t = useT();
  const scan = useScanLibrary();
  const meta = libraryTypeMeta(library.type);
  const percent = libraryScanProgressPercent(scans);
  let state: string;
  if (scans.some((entry) => entry.status === "running")) {
    state =
      percent === null
        ? t("web.setup.ready.scanRunning")
        : t("web.setup.ready.scanPercent", {
            percent: new Intl.NumberFormat(formatLocale(), { style: "percent" }).format(
              percent / 100,
            ),
          });
  } else if (scans.length > 0) state = t("web.setup.ready.scanQueued");
  else if (library.last_scanned_at) state = t("web.setup.ready.scanDone");
  else state = t("web.setup.ready.scanNone");

  return (
    <li className="setup-library">
      <meta.icon className="text-muted-foreground size-5" aria-hidden="true" />
      <div className="min-w-0 flex-1">
        <p dir="auto" className="align-with-page truncate font-medium">
          {library.name}
        </p>
        <p className="text-muted-foreground text-sm">{state}</p>
        {library.scan_warning_message ? (
          <p className="text-warning text-sm">{library.scan_warning_message}</p>
        ) : null}
      </div>
      {scans.length === 0 && (!library.last_scanned_at || library.scan_warning_message) ? (
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={scan.isPending}
          onClick={() => scan.mutate(library.id)}
        >
          {t("web.setup.ready.scanNow")}
        </Button>
      ) : null}
    </li>
  );
}

function isThisDevice(hostname: string): boolean {
  return (
    hostname === "localhost" ||
    hostname.endsWith(".localhost") ||
    hostname === "[::1]" ||
    /^127(\.\d{1,3}){3}$/.test(hostname)
  );
}

/**
 * How to reach the server from another device. The address always shows: app
 * codes are off on most servers, and a code made on localhost names an
 * address no other device can open.
 */
function Devices({ publicAddress, localAddress }: { publicAddress: string; localAddress: string }) {
  const t = useT();
  const capability = useAppKeyCapability();
  const { origin, hostname, port, protocol } = currentLocation();
  const local = isThisDevice(hostname);
  const home = localAddress || (local ? null : origin);
  const away = publicAddress !== "" && publicAddress !== home ? publicAddress : null;
  return (
    <section aria-labelledby="setup-devices" className="space-y-3">
      <h2 id="setup-devices" className="setup-subheading">
        {t("web.setup.ready.deviceTitle")}
      </h2>
      {home === null ? (
        <p className="setup-note">
          {t("web.setup.ready.deviceLocalhost", {
            port: port || (protocol === "https:" ? "443" : "80"),
          })}
        </p>
      ) : (
        <p className="setup-note">
          {t(away ? "web.setup.ready.deviceBodyBoth" : "web.setup.ready.deviceBody")}
        </p>
      )}
      {home ? (
        <Address address={home} label={away ? t("web.setup.ready.addressHome") : undefined} />
      ) : null}
      {away ? <Address address={away} label={t("web.setup.ready.addressAway")} /> : null}
      {!local && appCodesAvailable(capability) ? <OpenInSiloSection /> : null}
    </section>
  );
}

function Address({ address, label }: { address: string; label?: string }) {
  const t = useT();
  return (
    <div>
      {label ? <p className="setup-note">{label}</p> : null}
      <div className="setup-address">
        <code dir="ltr">{address}</code>
        <Button
          type="button"
          size="sm"
          variant="outline"
          onClick={() =>
            void copyTextToClipboard(address).then(
              () => toast.success(t("web.setup.ready.copied")),
              () => {},
            )
          }
        >
          {t("web.setup.ready.copyAddress")}
        </Button>
      </div>
    </div>
  );
}

interface NextStep {
  to: string;
  icon: LucideIcon;
  title: MessageKey;
  detail: MessageKey;
}

/** Offered when S3 backups are paused until SECRET_KEY is confirmed. */
const BACKUPS_KEY_STEP: NextStep = {
  to: "/admin/backups",
  icon: DatabaseBackup,
  title: "web.setup.ready.nextBackupsKey",
  detail: "web.admin.backups.warning.keyNotConfirmed",
};

/** Offered when Choices left the address blank. Invitation links need it, so it goes before them. */
const REMOTE_STEP: NextStep = {
  to: "/admin/settings/general",
  icon: Globe,
  title: "web.setup.ready.nextRemote",
  detail: "web.setup.ready.nextRemoteDetail",
};

/** Offered when Silo can't watch a library's folders, so new files wait for the nightly scan. */
const AUTOSCAN_STEP: NextStep = {
  to: "/admin/autoscan",
  icon: FolderSync,
  title: "web.setup.ready.nextAutoscan",
  detail: "web.setup.ready.nextAutoscanDetail",
};

const NEXT_STEPS: NextStep[] = [
  {
    to: "/admin/history-import",
    icon: History,
    title: "web.setup.ready.nextHistory",
    detail: "web.setup.ready.nextHistoryDetail",
  },
  {
    to: "/admin/users",
    icon: UserPlus,
    title: "web.setup.ready.nextInvite",
    detail: "web.setup.ready.nextInviteDetail",
  },
  {
    to: "/admin/settings/notifications",
    icon: Bell,
    title: "web.setup.ready.nextNotifications",
    detail: "web.setup.ready.nextNotificationsDetail",
  },
  {
    to: "/admin/settings/providers",
    icon: Captions,
    title: "web.setup.ready.nextSubtitles",
    detail: "web.setup.ready.nextSubtitlesDetail",
  },
];

/** Offered when this machine's card needs something, or it seems to have none. */
function graphicsStep(card: GraphicsCard | undefined): NextStep[] {
  if (!card || card.state === "ready" || card.state === "decided") return [];
  return [
    {
      to: "/admin/settings/playback",
      icon: Cpu,
      title: "web.setup.ready.nextGraphics",
      detail:
        card.state === "none"
          ? "web.setup.ready.nextGraphicsDetail"
          : "web.setup.ready.nextGraphicsWaiting",
    },
  ];
}

function NextSteps({
  settings,
  libraries,
}: {
  settings: Record<string, string>;
  libraries: Library[];
}) {
  const t = useT();
  const backups = useAdminBackups();
  const needsBackupKey =
    settings["backup.enabled"] !== "false" && keyConfirmationNeeded(backups.data);
  const unwatched = [...useWatchedLibraries(libraries).values()].includes(false);
  // Only a server left on automatic is worth telling: one with transcoding or
  // acceleration turned off was set that way.
  const automatic =
    settings["playback.transcode_enabled"] !== "false" &&
    (settings["playback.hw_accel"] || "auto") === "auto";
  const hardware = useHWAccelDetection(automatic);
  const card = automatic && hardware.data ? readGraphicsCard(hardware.data) : undefined;
  const steps = [
    ...(needsBackupKey ? [BACKUPS_KEY_STEP] : []),
    ...(unwatched ? [AUTOSCAN_STEP] : []),
    ...(settings[ADDRESS_KEY] ? [] : [REMOTE_STEP]),
    ...NEXT_STEPS,
    ...graphicsStep(card),
  ];
  return (
    <section aria-labelledby="setup-next">
      <h2 id="setup-next" className="setup-subheading">
        {t("web.setup.ready.nextTitle")}
      </h2>
      <ul className="setup-list">
        {steps.map((step) => (
          <li key={step.to}>
            <Link to={step.to} className="setup-next">
              <step.icon className="text-muted-foreground size-5 shrink-0" aria-hidden="true" />
              <span className="min-w-0 flex-1">
                <span className="setup-next-title block font-medium">{t(step.title)}</span>
                <span className="text-muted-foreground block text-sm">{t(step.detail)}</span>
              </span>
              <ChevronRight className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
            </Link>
          </li>
        ))}
      </ul>
    </section>
  );
}
