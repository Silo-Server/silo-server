import { type ReactNode, useCallback, useRef, useState } from "react";
import { Play } from "lucide-react";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useT } from "@/i18n";
import { formatEpisodeCode, formatEpisodeLabel } from "@/lib/episodeCardLabels";
import { BulletList, type BulletWording } from "@/player/companion/BulletList";
import { LastSeasonGroup } from "@/player/companion/LastSeasonGroup";
import { Notice } from "@/player/companion/Notice";
import { RecapNotice } from "@/player/companion/RecapNotice";
import { recapSpan } from "@/player/companion/recapSpan";
import { ScrollFade } from "@/player/companion/ScrollFade";
import { SoFarEvents } from "@/player/companion/SoFarEvents";
import { TranslationRow } from "@/player/companion/TranslationRow";
import { useRequestRecord, useTranslationStart } from "@/player/companion/useTranslationStart";
import {
  requestRecap,
  useWatchCompanionRead,
  type RecapSection,
} from "@/player/companion/useWatchCompanion";
import { formatTime } from "@/player/utils/formatTime";
import "@/styles/player-hud.css";

import { hasRecap, type CatchMeUp } from "./useCatchMeUp";

/**
 * The player's recap rows are drawn for the HUD, light on dark whatever the
 * theme. In this dialog they take the page's colors instead, so the dialog
 * reads in the light theme too.
 */
const THEMED_HUD =
  "[--hud-paper:var(--foreground)] [--hud-ash:var(--muted-foreground)] [--hud-hover:var(--accent)] [--companion-edge:var(--border)] [--companion-wash:var(--accent)]";

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section>
      <h3 className="hud-panel-section">{title}</h3>
      {children}
    </section>
  );
}

/**
 * The dialog behind a title page's "Catch me up": "So far" at the resume point,
 * "Previously on" (and, on a season's first episode, last season as a closed
 * group), and a button that plays what Play would, through `onPlay`. It reads
 * what the server holds and seeks nothing: the rows are text.
 */
export default function CatchMeUpDialog({
  catchMeUp,
  splitFilm,
  onPlay,
}: {
  catchMeUp: CatchMeUp;
  /** True when the version Play would start is one part of a film split across files. */
  splitFilm: boolean;
  /** Starts the playback the page's own Play would, with the page's audio and subtitle picks. */
  onPlay: (target: { content_id: string; file_id: string }) => void;
}) {
  const t = useT();
  const { contentId, fileId, isMovie, read, refetch, open, setOpen, refused } = catchMeUp;
  const [groupOpen, setGroupOpen] = useState(false);
  // The group unmounts when the dialog closes; what it asked for is kept here, for this page.
  const claim = useRequestRecord();
  const playRef = useRef<HTMLButtonElement>(null);
  // Each recap has its own tap between its translation and what it said; one read of the originals serves both.
  const [original, setOriginal] = useState({ previously: false, soFar: false });
  const originals = useWatchCompanionRead({
    contentId,
    fileId,
    titlePage: true,
    openLastSeason: false,
    original: true,
    enabled: open && (original.previously || original.soFar),
  });

  const previouslyRead = read?.previously;
  const soFarRead = read?.so_far;
  const lastSeason = read?.last_season;
  const target = read?.target;
  const resuming = (target?.resume_seconds ?? 0) > 0;

  // Play's own episode, named by its code: the read gives its id and nothing else.
  const episode = useCatalogItemDetail(open && !isMovie ? target?.content_id : undefined).data;
  const code =
    episode && episode.season_number != null && episode.episode_number != null
      ? formatEpisodeLabel({
          season_number: episode.season_number,
          episode_number: episode.episode_number,
          episode_labels: episode.episode_labels,
          air_date: episode.air_date,
        })
      : null;

  const translationAnswered = useCallback(() => void refetch(), [refetch]);
  const askPreviously = useCallback(
    () => requestRecap({ contentId, fileId, kind: "previously" }),
    [contentId, fileId],
  );
  const askSoFar = useCallback(
    () => requestRecap({ contentId, fileId, kind: "so_far" }),
    [contentId, fileId],
  );
  useTranslationStart({
    section: previouslyRead,
    key: open ? `title:${contentId}:${fileId ?? ""}:previously` : null,
    send: askPreviously,
    onAnswered: translationAnswered,
  });
  useTranslationStart({
    section: soFarRead,
    key: open ? `title:${contentId}:${fileId ?? ""}:so_far` : null,
    send: askSoFar,
    onAnswered: translationAnswered,
  });

  if (!read) return null;

  const wording: BulletWording = {
    label: (bulletEpisode, time) => {
      const bulletCode = formatEpisodeCode(bulletEpisode.season, bulletEpisode.number);
      return time === null
        ? bulletCode
        : t("web.detail.catchMeUp.bulletTime", { code: bulletCode, time });
    },
    cited: (bulletEpisode, time) =>
      t("web.detail.catchMeUp.citedLine", {
        code: bulletEpisode ? formatEpisodeCode(bulletEpisode.season, bulletEpisode.number) : "",
        time,
      }),
  };

  // What a row says while it has no text to show: writing, or that the request was refused.
  const notice = (section: RecapSection, kind: "so_far" | "previously") => {
    const writing =
      section.state === "preparing" || (section.state === "not_started" && !refused.has(kind));
    if (kind === "so_far" && writing) {
      return <Notice busy>{t("web.player.companion.state.preparingSoFar")}</Notice>;
    }
    return <RecapNotice section={section} kind="previously" refused={refused.has(kind)} />;
  };

  let subtitle: string | null = null;
  if (target) {
    const time = formatTime(target.resume_seconds);
    if (isMovie) {
      subtitle = resuming ? t("web.detail.catchMeUp.subtitleResumeMovie", { time }) : null;
    } else if (code) {
      subtitle = resuming
        ? t("web.detail.catchMeUp.subtitleResumeEpisode", { code, time })
        : episode?.title
          ? t("web.detail.catchMeUp.subtitleEpisodeWithTitle", { code, title: episode.title })
          : t("web.detail.catchMeUp.subtitleEpisode", { code });
    }
  }
  let playLabel = resuming ? t("web.detail.actions.resume") : t("web.detail.actions.play");
  if (code) {
    playLabel = resuming
      ? t("web.detail.catchMeUp.resumeEpisode", { code })
      : t("web.detail.catchMeUp.playEpisode", { code });
  }
  const play = () => {
    if (!target) return;
    setOpen(false);
    onPlay(target);
  };

  // The recap as the viewer asked to see it: translated, or as written.
  const soFar = original.soFar ? (originals.data?.so_far ?? soFarRead) : soFarRead;
  const previously = original.previously
    ? (originals.data?.previously ?? previouslyRead)
    : previouslyRead;
  const events = soFar?.events ?? [];
  const span = previously?.state === "ready" ? recapSpan(previously.bullets) : null;
  const premiere = previouslyRead?.state === "empty" && hasRecap(lastSeason);
  // The footer is about a recap, so it needs one that can be read.
  const summaryShown =
    events.length > 0 || previously?.state === "ready" || lastSeason?.state === "ready";
  // A split film's recap covers the part that plays.
  const movieHeading = splitFilm
    ? "web.detail.catchMeUp.soFarPart"
    : "web.detail.catchMeUp.soFarMovie";

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogContent
        {...(subtitle === null ? { "aria-describedby": undefined } : {})}
        className={`${THEMED_HUD} flex max-h-[min(85dvh,40rem)] flex-col gap-0 p-0 sm:max-w-md`}
        // Focus starts on Play, not on whichever recap row happens to come first.
        onOpenAutoFocus={(event) => {
          if (!playRef.current) return;
          event.preventDefault();
          playRef.current.focus();
        }}
      >
        <DialogHeader className="gap-1 px-4 pt-5 pb-2 text-start max-sm:*:data-[slot=dialog-title]:ps-0">
          <DialogTitle>{t("web.detail.catchMeUp.title")}</DialogTitle>
          {subtitle ? <DialogDescription>{subtitle}</DialogDescription> : null}
        </DialogHeader>

        <ScrollFade className="min-h-0 flex-1 pb-2">
          {hasRecap(soFarRead) && soFar ? (
            <Section
              title={
                events.length > 0
                  ? t(isMovie ? movieHeading : "web.detail.catchMeUp.soFarEpisode", {
                      time: formatTime(soFar.up_to_seconds ?? target?.resume_seconds ?? 0),
                    })
                  : t("web.player.companion.tabs.soFar")
              }
            >
              {events.length > 0 ? (
                <>
                  <SoFarEvents events={events} />
                  <div className="px-4 pt-1">
                    <TranslationRow
                      section={soFarRead}
                      asked={original.soFar}
                      onAsk={(asked) => setOriginal({ ...original, soFar: asked })}
                      arrived={originals.data?.so_far !== undefined}
                      read={originals}
                    />
                  </div>
                </>
              ) : (
                notice(soFar, "so_far")
              )}
            </Section>
          ) : null}

          {hasRecap(previouslyRead) && previously ? (
            <Section
              title={
                !span
                  ? t("web.player.companion.tabs.previously")
                  : span.first === span.last
                    ? t("web.detail.catchMeUp.previouslyEpisode", { episode: span.first })
                    : t("web.detail.catchMeUp.previouslyRange", {
                        first: span.first,
                        last: span.last,
                      })
              }
            >
              {previously.state === "ready" ? (
                <>
                  <BulletList
                    bullets={previously.bullets ?? []}
                    showSeason={false}
                    wording={wording}
                  />
                  <div className="px-4 pt-1">
                    <TranslationRow
                      section={previouslyRead}
                      asked={original.previously}
                      onAsk={(asked) => setOriginal({ ...original, previously: asked })}
                      arrived={originals.data?.previously !== undefined}
                      read={originals}
                    />
                  </div>
                </>
              ) : (
                notice(previously, "previously")
              )}
            </Section>
          ) : null}

          {premiere && episode?.season_number != null ? (
            <Section title={t("web.player.companion.tabs.previously")}>
              <Notice>
                {t("web.detail.catchMeUp.firstEpisodeOfSeason", { season: episode.season_number })}
              </Notice>
            </Section>
          ) : null}

          {hasRecap(lastSeason) ? (
            <LastSeasonGroup
              contentId={contentId}
              fileId={fileId}
              titlePage
              section={lastSeason}
              open={groupOpen}
              onOpenChange={setGroupOpen}
              wording={wording}
              refused={refused.has("last_season")}
              claim={claim}
            />
          ) : null}
        </ScrollFade>

        <DialogFooter className="items-center border-t px-4 py-3">
          {summaryShown ? (
            <p className="hud-item-secondary sm:me-auto">
              {t("web.player.companion.footer.plain")}
            </p>
          ) : null}
          {target ? (
            <Button ref={playRef} onClick={play} className="cursor-pointer gap-2 rounded-full">
              <Play aria-hidden="true" className="size-4 fill-current" />
              {playLabel}
            </Button>
          ) : null}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
