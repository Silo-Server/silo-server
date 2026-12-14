import { useId, useState, type ReactNode } from "react";
import { Loader2 } from "lucide-react";
import type {
  RequestMediaDetail,
  RequestMediaSeason,
  RequestVersion,
  RequestVersionOffer,
} from "@/api/types";
import { RequestVersionPicker } from "@/components/RequestVersion";
import { RequestOptionFields } from "@/components/RequestOptionFields";
import { optionsChanged, useRequestPicks } from "@/hooks/useRequestOptionPrompt";
import { LineTitle, TitleLineParts } from "@/components/TitleLine";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Switch } from "@/components/ui/switch";
import {
  useRequestDialogSubmit,
  useRequestMediaDetail,
  useTitleRequestOptions,
} from "@/hooks/queries/useRequests";
import {
  defaultRequestSeasons,
  formatRequestReason,
  formatRequestSeasonMeta,
  formatSeasonList,
  latestRequestSeason,
  requestInputFromMediaResult,
  seasonHasAired,
  seasonRequestable,
  upcomingRequestSeasons,
} from "@/lib/mediaRequests";
import { cn } from "@/lib/utils";
import { useT, useServerText, type Translate } from "@/i18n";

interface RequestSeasonsDialogProps {
  open: boolean;
  children?: ReactNode;
  initialVersion?: RequestVersion;
  /** A different version can be requested even when the title already plays. */
  upgrade?: { versions: RequestVersionOffer[]; busy: boolean; refresh: () => unknown };
  onOpenChange: (open: boolean) => void;
  tmdbID: number;
  /** Names the series while its detail loads. */
  title: string;
  /** The series' request detail when the caller has it; otherwise the dialog loads it when opened. */
  detail?: RequestMediaDetail;
}

/**
 * Picks the seasons of a series to request. Seasons already in the library or
 * already requested are shown but cannot be picked. Aired seasons still
 * missing start picked, and a request the viewer does not change leaves the
 * choice to the server, which picks the same ones by its own clock, or the
 * whole series when none has aired.
 */
export function RequestSeasonsDialog({
  open,
  children,
  onOpenChange,
  tmdbID,
  title,
  detail: givenDetail,
  initialVersion,
  upgrade,
}: RequestSeasonsDialogProps) {
  const t = useT();
  const loaded = useRequestMediaDetail("series", tmdbID, { enabled: open && !givenDetail });
  const detail = givenDetail ?? loaded.data;
  // A reopened dialog can show the detail from before a request until the
  // refetch lands; don't send from it.
  const refreshing = (!givenDetail && loaded.isFetching) || !!upgrade?.busy;
  const rowID = useId();
  const createRequest = useRequestDialogSubmit();
  // null keeps the default pick, so it follows the detail as it loads.
  const [picked, setPicked] = useState<number[] | null>(null);

  // The title offer determines eligible seasons. Only the scoped offer
  // below may supply profile choices and a submission token.
  const [tier, setTier] = useState(
    upgrade?.versions.length === 1 ? upgrade.versions[0]?.version : undefined,
  );
  const version = upgrade?.versions.find((candidate) => candidate.version === tier);
  const availableSeasons = upgrade ? (version?.available_seasons ?? []) : undefined;
  const regular = detail?.seasons ?? [];
  const seasons = availableSeasons
    ? regular
        .filter((s) => availableSeasons.includes(s.season_number))
        .map((s) => ({ ...s, availability: "missing" as const, requested: false }))
    : regular;
  const requestable = availableSeasons ? !!detail : (detail?.request.requestable ?? false);
  const choices = requestable ? seasons.filter(seasonRequestable) : [];
  const defaults = defaultRequestSeasons(choices);
  const selected = (picked ?? defaults).filter((number) =>
    choices.some((season) => season.season_number === number),
  );
  const inLibrary = detail?.availability === "available";
  // Untouched, the request names no seasons and the server decides. That
  // needs something for it to pick: an aired season still missing, or a
  // series outside the library (requested whole). A series in the library
  // with only upcoming seasons left needs them picked.
  const serverChooses =
    !availableSeasons &&
    picked === null &&
    (seasons.length === 0 || defaults.length > 0 || !inLibrary);
  const allPicked = choices.length > 0 && choices.every((s) => selected.includes(s.season_number));
  const latest = requestable ? latestRequestSeason(seasons) : null;
  const upcoming = upcomingRequestSeasons(choices);

  const text = useServerText();
  const [stale, setStale] = useState(false);
  const scope = serverChooses ? undefined : selected;
  const settings = useTitleRequestOptions(
    "series",
    tmdbID,
    scope,
    open && requestable && !refreshing && (serverChooses || selected.length > 0),
  );
  const [requireVersion, setRequireVersion] = useState(false);
  if (open && settings.offer?.automatic_unavailable && !requireVersion) setRequireVersion(true);
  if (!open && requireVersion) setRequireVersion(false);
  const { fields, chosen, reset } = useRequestPicks(
    settings.offer,
    stale,
    !!upgrade || !!initialVersion || requireVersion,
    version?.version ?? initialVersion,
  );

  const close = (next: boolean) => {
    if (!next) {
      setPicked(null);
      setStale(false);
      reset();
    }
    onOpenChange(next);
  };
  const toggle = (season: number, on: boolean) =>
    setPicked(
      on ? [...selected, season].sort((a, b) => a - b) : selected.filter((s) => s !== season),
    );
  const submit = () => {
    if (!detail || chosen === null || settings.loading || settings.failed) return;
    createRequest.mutate(
      { ...requestInputFromMediaResult(detail), seasons: scope, ...chosen },
      {
        onSuccess: () => close(false),
        onError: (error) => {
          if (optionsChanged(error)) {
            reset();
            setStale(true);
            if (upgrade) {
              setTier(undefined);
              setPicked(null);
              void upgrade.refresh();
            } else void settings.refresh();
          }
        },
      },
    );
  };

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("web.requests.seasons.title")}</DialogTitle>
          <DialogDescription>
            {requestable || !detail
              ? t("web.requests.seasons.choose", { title: detail?.title ?? title })
              : unavailableReason(t, detail.request.reason)}
          </DialogDescription>
        </DialogHeader>
        {children}
        {upgrade && (
          <RequestVersionPicker
            versions={upgrade.versions}
            selected={fields.version ?? version}
            stale={stale}
            disabled={upgrade.busy || createRequest.isPending}
            onVersion={(value) => {
              setTier(upgrade.versions.find((v) => v.version === value)?.version);
              setPicked(null);
              setStale(false);
              reset();
            }}
          />
        )}

        {!detail ? (
          <div className="text-muted-foreground flex items-center justify-center gap-2 py-10 text-sm">
            {loaded.isError ? (
              t("web.requests.seasons.loadFailed")
            ) : (
              <>
                <Loader2 className="size-4 animate-spin" aria-hidden="true" />
                {t("web.requests.seasons.loading")}
              </>
            )}
          </div>
        ) : upgrade && !version ? null : seasons.length === 0 ? (
          requestable ? (
            <p className="text-muted-foreground py-6 text-center text-sm">
              {t("web.requests.seasons.noSeasons")}
            </p>
          ) : null
        ) : (
          <>
            {picked === null && defaults.length === 0 && choices.length > 0 ? (
              <p className="text-muted-foreground text-sm">
                {inLibrary
                  ? t("web.requests.seasons.pickUpcoming")
                  : t("web.requests.seasons.noneAired")}
              </p>
            ) : null}
            {choices.length > 1 && (latest !== null || upcoming.length > 0) ? (
              <div className="flex flex-wrap gap-2">
                {latest !== null ? (
                  <Button variant="outline" size="sm" onClick={() => setPicked([latest])}>
                    {t("web.requests.seasons.latest")}
                  </Button>
                ) : null}
                {upcoming.length > 0 ? (
                  <Button variant="outline" size="sm" onClick={() => setPicked(upcoming)}>
                    {t("web.requests.seasons.upcoming")}
                  </Button>
                ) : null}
              </div>
            ) : null}
            <div className="max-h-[min(60vh,28rem)] overflow-y-auto rounded-md border">
              {choices.length > 1 ? (
                <label className="bg-muted/40 flex cursor-pointer items-center gap-3 border-b px-3 py-2.5 text-sm font-medium">
                  <Switch
                    checked={allPicked}
                    onCheckedChange={(on) =>
                      setPicked(on ? choices.map((s) => s.season_number) : [])
                    }
                  />
                  {t("web.requests.seasons.all")}
                </label>
              ) : null}
              <ul className="divide-border divide-y">
                {seasons.map((season) => {
                  const choosable = choices.includes(season);
                  const metaID = `${rowID}-${season.season_number}-meta`;
                  const statusID = `${rowID}-${season.season_number}-status`;
                  return (
                    <li key={season.season_number}>
                      <label
                        className={cn(
                          "flex items-center gap-3 px-3 py-2.5 text-sm",
                          choosable ? "cursor-pointer" : "text-muted-foreground",
                        )}
                      >
                        <Switch
                          checked={
                            choosable ? selected.includes(season.season_number) : season.requested
                          }
                          disabled={!choosable}
                          onCheckedChange={(on) => toggle(season.season_number, on)}
                          aria-label={t("web.requests.seasons.season", {
                            number: season.season_number,
                          })}
                          aria-describedby={`${metaID} ${statusID}`}
                        />
                        <span className="min-w-0 flex-1">
                          <span className="flex flex-wrap overflow-hidden font-medium">
                            <TitleLineParts>{seasonName(t, season)}</TitleLineParts>
                          </span>
                          <span id={metaID} className="text-muted-foreground block text-xs">
                            {formatRequestSeasonMeta(season)}
                          </span>
                        </span>
                        <SeasonStatus season={season} id={statusID} />
                      </label>
                    </li>
                  );
                })}
              </ul>
            </div>
          </>
        )}

        {settings.failed ? (
          <div className="flex items-center justify-between gap-2 text-sm" role="alert">
            {text(
              "web.requests.options.failure",
              undefined,
              "Could not load request options. Try again.",
            )}
            <Button
              size="sm"
              variant="outline"
              disabled={settings.loading}
              onClick={() => void settings.refresh()}
            >
              {t("common.retry")}
            </Button>
          </div>
        ) : settings.offer ? (
          <RequestOptionFields
            {...fields}
            versions={upgrade ? undefined : fields.versions}
            stale={upgrade ? !fields.version : fields.stale}
            disabled={createRequest.isPending || settings.loading}
          />
        ) : null}
        <DialogFooter>
          <Button variant="outline" onClick={() => close(false)}>
            {t("common.cancel")}
          </Button>
          {/* The label lists the picked seasons, so it can be wider than the dialog: the
              button shrinks beside Cancel and the list ends in "…", while the words around
              it stay whole, since the verb comes after the list in some languages. */}
          <Button
            onClick={submit}
            disabled={
              !detail ||
              !requestable ||
              refreshing ||
              settings.loading ||
              settings.failed ||
              chosen === null ||
              (!serverChooses && selected.length === 0) ||
              createRequest.isPending
            }
            className="min-w-0 shrink gap-2"
          >
            {(createRequest.isPending || refreshing || settings.loading) && (
              <Loader2 className="size-4 animate-spin" />
            )}
            <span className="flex min-w-0 whitespace-pre">
              {selected.length > 0 ? (
                t("web.requests.seasons.requestSeasons", {
                  seasons: <span className="truncate">{formatSeasonList(selected)}</span>,
                })
              ) : (
                <span className="truncate">
                  {serverChooses
                    ? t("web.requests.seasons.requestSeries")
                    : t("web.requests.request")}
                </span>
              )}
            </span>
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** "Season 2", or "Season 2: Name" with the name in a `LineTitle`. */
function seasonName(t: Translate, season: RequestMediaSeason): ReactNode {
  const numberText = String(season.season_number);
  const number = t("web.requests.seasons.season", { number: season.season_number });
  // TMDB's generic name is English ("Season 2"); compare with that, not the translation.
  return season.name && season.name !== `Season ${numberText}` && season.name !== number
    ? t("web.requests.seasons.seasonNamed", {
        number: season.season_number,
        name: <LineTitle>{season.name}</LineTitle>,
      })
    : number;
}

/** Why no season can be picked, for a series the viewer cannot request now. */
function unavailableReason(t: Translate, reason?: string): string {
  switch (reason) {
    case "already_available":
      return t("web.requests.seasons.allAvailable");
    case "already_requested":
      return t("web.requests.seasons.alreadyRequested");
    default:
      return t("web.requests.seasons.reason", { reason: formatRequestReason(reason) });
  }
}

/** Where a season stands: in the library, requested, or not out yet. */
export function SeasonStatus({
  season,
  className,
  id,
}: {
  season: RequestMediaSeason;
  className?: string;
  id?: string;
}) {
  const t = useT();
  const label =
    season.availability === "available"
      ? t("web.requests.seasons.inLibrary")
      : season.requested
        ? t("web.requests.seasons.requested")
        : season.availability === "partial"
          ? t("web.requests.seasons.partlyInLibrary")
          : seasonHasAired(season)
            ? null
            : season.air_date && season.episode_count > 0
              ? t("web.requests.seasons.notAired")
              : t("web.requests.seasons.notAnnounced");
  if (!label) return null;
  return (
    <span
      id={id}
      className={cn("text-muted-foreground shrink-0 text-xs whitespace-nowrap", className)}
    >
      {label}
    </span>
  );
}
