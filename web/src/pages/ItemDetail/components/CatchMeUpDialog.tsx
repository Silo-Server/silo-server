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
import { codeNumber, useT } from "@/i18n";
import { episodeOwnTitle, formatEpisodeCode, formatEpisodeLabel } from "@/lib/episodeCardLabels";
import type { BulletWording } from "@/player/companion/BulletList";
import { LastSeasonGroup } from "@/player/companion/LastSeasonGroup";
import { Notice } from "@/player/companion/Notice";
import { RecapArrival } from "@/player/companion/RecapArrival";
import { recapNotice, recapWaiting } from "@/player/companion/recapStatus";
import { ScrollFade } from "@/player/companion/ScrollFade";
import { TranslationRow } from "@/player/companion/TranslationRow";
import { useRequestRecord, useTranslationStart } from "@/player/companion/useTranslationStart";
import {
  requestRecap,
  useRecappedEpisodes,
  useWatchCompanionRead,
  type RecapSection,
  type RecappedEpisode,
} from "@/player/companion/useWatchCompanion";
import { POINT_STEP_SECONDS } from "@/player/companion/usePausePoint";
import { formatTime } from "@/player/utils/formatTime";
import "@/styles/player-hud.css";

import { RecapRead } from "./RecapRead";
import { RecapTimeline } from "./RecapTimeline";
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
 * The dialog behind a title page's "Catch me up": the season's earlier episodes
 * in order (or, on a season's first episode, last season as a closed group), then
 * the title Play resumes up to where the viewer stopped, and a button that plays
 * what Play would, through `onPlay`. It reads what the server holds and seeks nothing.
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
  // One switch shows the whole recap as written, in place of its translation.
  const [original, setOriginal] = useState(false);
  const originals = useWatchCompanionRead({
    contentId,
    fileId,
    titlePage: true,
    openLastSeason: false,
    original: true,
    enabled: open && original,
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

  const recapped = useRecappedEpisodes(contentId, target?.file_id, {
    ready: open && !isMovie && previouslyRead?.state === "ready",
    original,
  });
  const recappedRefetch = recapped.refetch;
  // An opened episode is translated once; a refusal leaves it as written.
  const translateEpisode = ({ episode: opened, translation }: RecappedEpisode) => {
    if (translation?.state !== "not_started") return;
    if (!claim(`${target?.file_id ?? ""}:${opened.id}:${translation.language}`)) return;
    void requestRecap({
      contentId,
      fileId: target ? Number(target.file_id) : undefined,
      kind: "episode",
      episodeId: opened.id,
    }).then(
      () => recappedRefetch(),
      () => {},
    );
  };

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

  const isWriting = (section: RecapSection, kind: "so_far" | "previously") =>
    recapWaiting(section, refused.has(kind));
  // What a row says when it has no text to show and none is being written.
  const notice = (section: RecapSection, kind: "so_far" | "previously") =>
    recapNotice(t, section, "previously", refused.has(kind));

  const episodeTitle = episodeOwnTitle(episode?.episode_number, episode?.title);
  let subtitle: string | null = null;
  if (target) {
    const time = formatTime(target.resume_seconds);
    if (isMovie) {
      subtitle = resuming ? t("web.detail.catchMeUp.subtitleResumeMovie", { time }) : null;
    } else if (code) {
      subtitle = resuming
        ? t("web.detail.catchMeUp.subtitleResumeEpisode", { code, time })
        : episodeTitle
          ? t("web.detail.catchMeUp.subtitleEpisodeWithTitle", { code, title: episodeTitle })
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
  const shown = original ? (originals.data ?? read) : read;
  const soFar = shown.so_far;
  const previously = shown.previously;
  const events = soFar?.events ?? [];
  // One recap can be translated while the other still is not, or could not be: each says so.
  const translationRows = (["preparing", "failed", "ready"] as const)
    .map((state) =>
      [previouslyRead, soFarRead].find((section) => section?.translation?.state === state),
    )
    .filter((section) => section !== undefined);
  // The file can lose its text track between opening the menu and requesting
  // the recap or switching to its original language.
  const lostSubtitles =
    (soFarRead?.reason === "no_subtitles" || soFar?.reason === "no_subtitles") &&
    previously.state === "empty" &&
    !hasRecap(lastSeason);
  const previouslyShown = !lostSubtitles && hasRecap(previouslyRead);
  const premiere = previouslyRead?.state === "empty" && hasRecap(lastSeason);
  // The footer is about a recap, so it needs one that can be read.
  const summaryShown =
    events.length > 0 ||
    previously?.state === "ready" ||
    (groupOpen && lastSeason?.state === "ready");
  // A split film's recap covers the part that plays.
  const movieHeading = splitFilm
    ? "web.detail.catchMeUp.soFarPart"
    : "web.detail.catchMeUp.soFarMovie";

  const soFarHeading = () => {
    if (events.length === 0) return t("web.player.companion.tabs.soFar");
    const time = formatTime(soFar?.up_to_seconds ?? target?.resume_seconds ?? 0);
    if (isMovie) return t(movieHeading, { time });
    return episode?.episode_number != null
      ? t("web.detail.catchMeUp.currentEpisode", {
          episode: codeNumber(episode.episode_number),
          time,
        })
      : t("web.detail.catchMeUp.soFarEpisode", { time });
  };
  // Under the events of an earlier point: where those of the resume point stand.
  const standInNotice = () => {
    if (!soFarRead || soFarRead.state === "ready") return null;
    if (!isWriting(soFarRead, "so_far")) {
      return <Notice>{t("web.player.companion.state.failed")}</Notice>;
    }
    const resume = target?.resume_seconds ?? 0;
    return (
      <Notice busy>
        {t("web.player.companion.soFar.writingUpTo", {
          time: formatTime(resume - (resume % POINT_STEP_SECONDS)),
        })}
      </Notice>
    );
  };
  // Where the viewer stopped: what happened in this title up to there, always open.
  const current =
    hasRecap(soFarRead) && soFar && soFar.state !== "empty" ? (
      <>
        <h3 className="mb-0.5 text-[0.8125rem] font-semibold">{soFarHeading()}</h3>
        <div className="-mx-4">
          <RecapArrival
            busy={events.length === 0 && isWriting(soFar, "so_far")}
            label={t("web.player.companion.state.preparingSoFar")}
            notice={events.length === 0 ? notice(soFar, "so_far") : null}
            rows={1}
            timed={false}
            version={events.length > 0 ? soFar.up_to_seconds : undefined}
          >
            {events.length > 0 ? (
              <>
                <div data-arrives="" className="px-4">
                  <RecapRead sentences={events} />
                </div>
                {standInNotice()}
              </>
            ) : null}
          </RecapArrival>
        </div>
      </>
    ) : null;

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogContent
        {...(subtitle === null ? { "aria-describedby": undefined } : {})}
        className={`${THEMED_HUD} flex max-h-[min(85dvh,40rem)] flex-col gap-0 p-0 sm:max-w-xl`}
        // Focus starts on Play, not on whichever recap row happens to come first.
        onOpenAutoFocus={(event) => {
          if (!playRef.current) return;
          event.preventDefault();
          playRef.current.focus();
        }}
      >
        <DialogHeader className="gap-1 px-5 pt-5 pb-3 text-start max-sm:*:data-[slot=dialog-title]:ps-0">
          <DialogTitle>{t("web.detail.catchMeUp.title")}</DialogTitle>
          {subtitle ? <DialogDescription>{subtitle}</DialogDescription> : null}
        </DialogHeader>

        {translationRows.length > 0 ? (
          <div className="bg-muted/40 border-y px-5 pt-1.5 pb-0.5">
            {translationRows.map((section) => (
              <TranslationRow
                key={section.translation?.state}
                section={section}
                asked={original}
                onAsk={setOriginal}
                arrived={originals.data !== undefined}
                read={originals}
              />
            ))}
          </div>
        ) : null}

        <ScrollFade className="min-h-0 flex-1 py-3">
          {lostSubtitles ? (
            <p role="status" className="px-5 py-3 text-sm">
              {t("web.player.companion.justSaid.noSubtitles")}
            </p>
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
          {isMovie ? (
            <div className="px-5">{current}</div>
          ) : (
            <RecapArrival
              busy={previouslyShown && isWriting(previously, "previously")}
              label={t("web.player.companion.state.preparingPreviously")}
              notice={previouslyShown ? notice(previously, "previously") : null}
              timed={false}
            >
              <RecapTimeline
                bullets={previously.state === "ready" ? (previously.bullets ?? []) : []}
                details={recapped.data?.items ?? []}
                current={current}
                onOpen={translateEpisode}
              />
            </RecapArrival>
          )}
        </ScrollFade>

        <DialogFooter className="items-center border-t px-5 py-3">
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
