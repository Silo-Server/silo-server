// The episode order dialog's Seasons and Absolute layouts: the show as the
// chosen order lays it out, read-only, with the file Silo links to each
// episode. Moving episodes or renaming seasons happens in the Custom layout.
import { useMemo, useState, type ReactNode } from "react";
import { FileSearch, Info, Loader2, TriangleAlert } from "lucide-react";
import { ArtworkImg, EpisodeSummary, VirtualEpisodeList } from "@/components/ArrangeSeasonsRows";
import { ClampedText } from "@/components/ClampedText";
import { Button } from "@/components/ui/button";
import {
  useCustomSeasons,
  type CustomSeasonEpisode,
  type CustomSeasons,
  type EpisodeOrderChoice,
} from "@/hooks/queries/episodeOrder";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { usePaneScrollElement } from "@/hooks/usePaneScrollElement";
import { useT } from "@/i18n";
import {
  asProvider,
  bestTitledFiles,
  fileOrderLabel,
  fitOf,
  providerLabel,
  suggestedFiles,
  titleMismatches,
  type FileOrder,
  type Provider,
} from "@/lib/seriesOrdering";
import { cn } from "@/lib/utils";
import { seasonLabel } from "@/lib/arrangeSeasons";

/** A season as the read-only layouts show it. */
interface ShownSeason {
  number: number;
  title: string;
  overview: string;
  posterUrl?: string;
  episodes: CustomSeasonEpisode[];
}

/**
 * The order's seasons, or for the Absolute layout its regular episodes as one
 * season numbered from 1; Specials last.
 */
function shownSeasons(data: CustomSeasons, absolute: boolean): ShownSeason[] {
  const shown = data.seasons.map((s) => ({
    number: s.number,
    title: s.provider_title,
    overview: s.provider_overview,
    posterUrl: s.provider_poster_url,
    episodes: s.episodes,
  }));
  if (!absolute) return shown;
  const regular = shown.filter((s) => s.number !== 0);
  return [
    {
      number: 1,
      title: "",
      overview: "",
      posterUrl: regular[0]?.posterUrl,
      episodes: regular.flatMap((s) => s.episodes),
    },
    ...shown.filter((s) => s.number === 0),
  ];
}

const withFile = (episodes: CustomSeasonEpisode[]) => episodes.filter((e) => e.file).length;

export function EpisodeOrderSeasonsView({
  contentId,
  choice,
  structure,
  files,
  orderLabel,
  busy = false,
  onReadFilesAs,
}: {
  contentId: string;
  /** The Seasons or Absolute choice being shown. */
  choice: EpisodeOrderChoice;
  /** The provider the chosen order belongs to. */
  structure: Provider;
  /** The order the file names follow. */
  files: FileOrder;
  /** The chosen order's name, which "order" files are named in. */
  orderLabel: string;
  /** Custom is loading in its place: shown dimmed, without input. */
  busy?: boolean;
  onReadFilesAs: (files: FileOrder) => void;
}) {
  const t = useT();
  // The order's seasons with stills, posters and files, as the arranger
  // would start from them, and how the files fit the order.
  const query = useCustomSeasons(contentId, true, { ...choice, layout: "custom" }, true);
  // Another order is loading: the last one stays, dimmed.
  const switching = query.isPlaceholderData || busy;
  const data = query.data;
  const absolute = choice.layout === "absolute";
  const seasons = useMemo(() => (data ? shownSeasons(data, absolute) : []), [data, absolute]);
  const [seasonNumber, setSeasonNumber] = useState<number | null>(null);
  const [showFiles, setShowFiles] = useState(false);
  const { paneRef, bodyRef, scrollElement } = usePaneScrollElement();
  const regular = seasons.filter((s) => s.number !== 0);
  const specials = seasons.find((s) => s.number === 0);
  const shown =
    seasons.find((s) => s.number === seasonNumber) ??
    seasons.find((s) => s.episodes.some((e) => e.file)) ??
    seasons[0];
  const missingFiles = data ? data.file_count - data.matched_files : 0;
  // Files whose numbers fit but whose titles name other episodes would play
  // under the wrong title: that leads, with the reading whose titles agree.
  const mismatched = titleMismatches(fitOf(data, files, structure));
  const titledBetter = mismatched > 0 ? bestTitledFiles(data, files, structure) : undefined;
  const titleSuggestion = titledBetter !== files ? titledBetter : undefined;
  const placeSuggestion = suggestedFiles(data, files, structure);
  const readAs = (suggestion: FileOrder) => ({
    label: t("web.item.episodeOrder.preview.readAs", {
      order: fileOrderLabel(t, suggestion, orderLabel),
    }),
    onClick: () => onReadFilesAs(suggestion),
  });
  const provider = providerLabel(data?.structure_provider || structure);

  if (!data) {
    return (
      <div className="text-muted-foreground flex flex-1 items-center justify-center gap-2 p-10 text-sm">
        {query.isError ? (
          t("web.item.episodeOrder.preview.failed")
        ) : (
          <>
            <Loader2 className="size-4 animate-spin" aria-hidden="true" />
            {t("web.item.episodeOrder.preview.loading")}
          </>
        )}
      </div>
    );
  }
  if (data.structure_provider === "") {
    return (
      <div className="p-5">
        <Notice tone="info" title={t("web.item.episodeOrder.preview.empty")} />
      </div>
    );
  }

  const regularEpisodes = regular.flatMap((s) => s.episodes);
  const linked = withFile(regularEpisodes);
  // Regular episodes without a file, or files left unplaced, are worth a
  // look; specials without files are usual and leave the counts neutral.
  const filesShort = missingFiles > 0 || linked < regularEpisodes.length;
  const nameOf = (s: ShownSeason) => seasonLabel(t, s.number, s.title);
  const withFileText = (s: ShownSeason) =>
    t(
      s.number === 0
        ? "web.item.episodeOrder.preview.specialsWithFile"
        : "web.item.episodeOrder.preview.withFile",
      { linked: withFile(s.episodes), count: s.episodes.length },
    );
  const seasonButton = (s: ShownSeason) => {
    const meta = [
      t("web.item.arrangeSeasons.episodeCount", { count: s.episodes.length }),
      withFileText(s),
    ];
    return (
      <li key={s.number}>
        <button
          type="button"
          onClick={() => setSeasonNumber(s.number)}
          aria-current={s.number === shown?.number}
          className={cn(
            "flex w-full items-center gap-2.5 rounded-lg border border-transparent px-2.5 py-1.5 text-start",
            s.number === shown?.number ? "bg-primary/10 border-primary/30" : "hover:bg-accent/50",
          )}
        >
          {s.number !== 0 && (
            <span className="bg-surface border-border/60 h-12 w-8 shrink-0 overflow-hidden rounded-md border">
              <ArtworkImg src={s.posterUrl} className="h-full w-full object-cover" />
            </span>
          )}
          <span className="min-w-0 flex-1">
            <span className="block text-sm leading-snug font-medium text-pretty">{nameOf(s)}</span>
            <span className="text-muted-foreground block text-xs">{meta.join(" · ")}</span>
          </span>
        </button>
      </li>
    );
  };

  return (
    <div className="motion-safe:animate-in motion-safe:fade-in-0 flex min-h-0 flex-1 flex-col motion-safe:duration-200 max-sm:flex-none">
      <div className="border-border/10 text-muted-foreground flex shrink-0 flex-wrap items-center gap-x-4 gap-y-2 border-b px-5 py-2.5 text-xs">
        <span>{t("web.item.arrangeSeasons.seasonCount", { count: regular.length })}</span>
        <span className={cn(filesShort && "text-warning-label font-medium")}>
          {t("web.item.episodeOrder.preview.withFile", {
            linked,
            count: regularEpisodes.length,
          })}
        </span>
        {specials && specials.episodes.length > 0 && <span>{withFileText(specials)}</span>}
        {switching && <Loader2 className="size-3.5 animate-spin" aria-hidden="true" />}
        <span className="min-w-0 flex-1 basis-60">{t("web.item.episodeOrder.readOnlyHint")}</span>
      </div>

      {(data.structure_provider !== structure || mismatched > 0 || missingFiles > 0) && (
        <div className="shrink-0 px-5 pt-4">
          {data.structure_provider !== structure && (
            <Notice
              tone="info"
              title={t("web.item.episodeOrder.preview.fallback", {
                provider: providerLabel(structure),
                other: providerLabel(asProvider(data.structure_provider)),
              })}
            />
          )}
          {mismatched > 0 && (
            <Notice
              tone="warn"
              title={t("web.item.episodeOrder.preview.titleMismatch", { count: mismatched })}
              action={titleSuggestion ? readAs(titleSuggestion) : undefined}
            >
              {t("web.item.episodeOrder.preview.titleMismatchBody")}
            </Notice>
          )}
          {missingFiles > 0 && (
            <Notice
              tone="warn"
              title={t("web.item.episodeOrder.preview.unmatchedTitle", { count: missingFiles })}
              action={
                // One button per reading: the title warning above may offer it.
                placeSuggestion && placeSuggestion !== titleSuggestion
                  ? readAs(placeSuggestion)
                  : undefined
              }
            >
              {data.unmatched_files.length > 0 && (
                <>
                  <button
                    type="button"
                    aria-expanded={showFiles}
                    onClick={() => setShowFiles((on) => !on)}
                    className="text-foreground font-medium underline-offset-2 hover:underline"
                  >
                    {t(
                      showFiles
                        ? "web.item.episodeOrder.preview.hideFiles"
                        : "web.item.episodeOrder.preview.showFiles",
                    )}
                  </button>
                  {showFiles && (
                    <ul className="mt-1 max-h-40 space-y-0.5 overflow-y-auto font-mono text-[0.6875rem]">
                      {data.unmatched_files.map((name) => (
                        <li key={name} className="truncate" title={name}>
                          {name}
                        </li>
                      ))}
                      {missingFiles > data.unmatched_files.length && (
                        <li className="font-sans">
                          {t("web.item.episodeOrder.preview.moreFiles", {
                            count: missingFiles - data.unmatched_files.length,
                          })}
                        </li>
                      )}
                    </ul>
                  )}
                </>
              )}
            </Notice>
          )}
        </div>
      )}

      <div
        ref={bodyRef}
        aria-busy={switching}
        inert={switching}
        className={cn(
          "flex min-h-0 flex-1 flex-col transition-opacity max-sm:flex-none sm:max-h-[70vh] sm:overflow-y-auto md:max-h-none md:flex-row md:overflow-hidden",
          switching && "pointer-events-none opacity-50",
        )}
      >
        <aside className="border-border/10 min-h-0 shrink-0 p-3 md:w-[320px] md:overflow-y-auto md:border-e xl:w-[420px]">
          <h2 className="px-1.5 pb-2 text-sm font-semibold">
            {t("web.item.arrangeSeasons.seasons")}
          </h2>
          <ul className="space-y-1">{regular.map(seasonButton)}</ul>
          {specials && (
            <ul className="border-border/60 mt-2 border-t pt-2">{seasonButton(specials)}</ul>
          )}
        </aside>

        <section ref={paneRef} className="min-h-0 min-w-0 flex-1 p-5 md:overflow-y-auto">
          {shown && (
            <>
              <SeasonHeader
                season={shown}
                name={nameOf(shown)}
                provider={absolute || shown.number === 0 ? undefined : provider}
              />
              <VirtualEpisodeList
                // Each season scrolls from its top.
                key={shown.number}
                keys={shown.episodes.map((e) => e.key)}
                scrollElement={scrollElement}
                renderRow={(_, i) => {
                  const episode = shown.episodes[i];
                  return episode ? (
                    <div className="border-border/40 flex items-center gap-3 border-b px-3 py-2">
                      <EpisodeSummary
                        episode={episode}
                        provider={provider}
                        season={absolute && shown.number !== 0 ? 1 : shown.number}
                        // Seasons and Specials keep the order's numbers;
                        // Absolute counts its one season from 1.
                        number={
                          absolute && shown.number !== 0 ? i + 1 : episode.provider_episode || i + 1
                        }
                      />
                    </div>
                  ) : null;
                }}
              />
            </>
          )}
        </section>
      </div>
    </div>
  );
}

/**
 * The shown season's heading: its poster beside the name, and where its
 * details come from with the start of its description.
 */
function SeasonHeader({
  season,
  name,
  provider,
}: {
  season: ShownSeason;
  name: string;
  /** The provider the season's details come from; none for Absolute and Specials. */
  provider?: string;
}) {
  const t = useT();
  return (
    <div className="mb-4 flex items-start gap-4">
      {provider && (
        <ArtworkImg
          src={season.posterUrl}
          lazy={false}
          className="border-border aspect-[2/3] w-16 shrink-0 rounded-lg border object-cover"
        />
      )}
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h2 className="text-xl font-semibold tracking-tight">{name}</h2>
          <span className="text-muted-foreground text-sm">
            {t("web.item.arrangeSeasons.episodeCount", { count: season.episodes.length })}
          </span>
          {provider && (
            <span className="text-muted-foreground text-xs">
              {t("web.item.arrangeSeasons.fromProvider", { provider, number: season.number })}
            </span>
          )}
        </div>
        {provider && season.overview && (
          <ClampedText
            as="p"
            kind="metadata"
            text={season.overview}
            className="text-muted-foreground line-clamp-3 max-w-4xl text-sm leading-relaxed"
            title={season.overview}
          />
        )}
      </div>
    </div>
  );
}

/**
 * A save the server stored whose renumbering did not start: the admin can
 * start it with a refresh of the series, which closes the dialog.
 */
export function SavedNotAppliedNotice({
  contentId,
  onRefreshing,
}: {
  contentId: string;
  onRefreshing: () => void;
}) {
  const t = useT();
  const refresh = useRefreshItemMetadata();
  return (
    <Notice
      tone="warn"
      title={t("web.item.episodeOrder.savedNotApplied")}
      action={{
        label: t("web.item.episodeOrder.refreshSeries"),
        icon: false,
        onClick: () => {
          refresh.mutate({ item: { content_id: contentId, type: "series" }, mode: "quick" });
          onRefreshing();
        },
      }}
    />
  );
}

// Matches the admin RestartBanner: icon tile, title and explanation, and the
// action as a button on the end (wrapping under the text when narrow).
export function Notice({
  title,
  tone,
  action,
  children,
}: {
  title: string;
  tone: "warn" | "info";
  action?: { label: string; onClick: () => void; icon?: boolean };
  children?: ReactNode;
}) {
  const Icon = tone === "warn" ? TriangleAlert : Info;
  return (
    <div
      role="status"
      className={cn(
        "mb-4 flex flex-wrap items-center gap-3 rounded-2xl border px-4 py-3",
        tone === "warn"
          ? "border-amber-500/30 bg-[linear-gradient(calc(90deg*var(--dir-sign)),color-mix(in_srgb,var(--warning)_16%,transparent),color-mix(in_srgb,var(--warning)_6%,transparent))]"
          : "border-border bg-surface",
      )}
    >
      <span
        className={cn(
          "grid size-7 shrink-0 place-items-center self-start rounded-lg",
          tone === "warn"
            ? "bg-amber-500/15 text-amber-600 dark:text-amber-400"
            : "bg-muted text-muted-foreground",
        )}
      >
        <Icon className="size-3.5" aria-hidden="true" />
      </span>
      <div className="min-w-0 flex-1 basis-64">
        <p className="text-[0.8125rem] font-medium">{title}</p>
        {children && (
          <div className="text-muted-foreground text-[0.71875rem] leading-relaxed">{children}</div>
        )}
      </div>
      {action && (
        <Button size="sm" className="shrink-0" onClick={action.onClick}>
          {action.icon !== false && <FileSearch className="size-3.5" aria-hidden="true" />}
          {action.label}
        </Button>
      )}
    </div>
  );
}
