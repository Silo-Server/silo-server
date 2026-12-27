import { useState } from "react";

import { useT } from "@/i18n";

import { formatTime } from "../utils/formatTime";
import { Notice } from "./Notice";
import { ScrollFade } from "./ScrollFade";
import { SoFarEvents } from "./SoFarEvents";
import { TranslationRow } from "./TranslationRow";
import { POINT_STEP_SECONDS, SO_FAR_FLOOR_SECONDS } from "./usePausePoint";
import type { SoFar } from "./useSoFar";
import { useWatchCompanionRead } from "./useWatchCompanion";

interface SoFarTabProps {
  /** The movie or episode playing, and the file: the original is read for the same point. */
  contentId: string;
  fileId: number;
  soFar: SoFar;
  /** The playhead when the panel opened, in whole seconds: it says whether "So far" could exist yet. */
  openedAt: number;
  /** True while the file playing is one part of a film split across files: the list covers that part. */
  splitFilm: boolean;
  /** A Watch Party guest cannot seek: the events are text only. */
  canSeek: boolean;
  /** Seeks the player to a position in the file, in seconds. */
  onSeek: (seconds: number) => void;
}

/**
 * "So far": what happened up to the point the viewer last paused at. The list
 * belongs to that point and stays as it was until the viewer pauses somewhere
 * else: replaying an event moves the playhead, never the list. An event rests
 * on a subtitle line, and tapping it seeks to that line in this file. Every
 * text here comes from the AI provider, and renders as text, never as markup.
 * Events translated into the interface language say so, and one tap shows
 * them as written.
 */
export function SoFarTab({
  contentId,
  fileId,
  soFar,
  openedAt,
  splitFilm,
  canSeek,
  onSeek,
}: SoFarTabProps) {
  const t = useT();
  const { point, read } = soFar;
  const [original, setOriginal] = useState(false);
  const originalRead = useWatchCompanionRead({
    contentId,
    fileId,
    openLastSeason: false,
    at: point ?? undefined,
    original: true,
    enabled: original && soFar.usable,
  });
  const translated = read?.so_far;
  // The original read answers a moment after the tap; the translation stays until then.
  const section = original ? (originalRead.data?.so_far ?? translated) : translated;
  const events = section?.events ?? [];
  const movie = read?.previously.state === "empty" && read.previously.reason === "not_an_episode";

  let scope: string | null = null;
  let body: React.ReactNode;
  if (point === null || point < SO_FAR_FLOOR_SECONDS) {
    const early = (point ?? openedAt) < SO_FAR_FLOOR_SECONDS;
    body = (
      <Notice>
        {early
          ? t("web.player.companion.soFar.tooEarly")
          : t("web.player.companion.soFar.notStarted")}
      </Notice>
    );
  } else if (events.length > 0) {
    const time = formatTime(section?.up_to_seconds ?? point);
    if (!movie) scope = t("web.player.companion.soFar.scopeEpisode", { time });
    else if (splitFilm) scope = t("web.player.companion.soFar.scopePart", { time });
    else scope = t("web.player.companion.soFar.scopeMovie", { time });
    body = (
      <>
        <SoFarEvents events={events} onSeek={canSeek ? onSeek : undefined} />
        {soFar.writing ? (
          <Notice busy>
            {t("web.player.companion.soFar.writingUpTo", {
              time: formatTime(point - (point % POINT_STEP_SECONDS)),
            })}
          </Notice>
        ) : soFar.refused || section?.state === "failed" ? (
          <Notice>{t("web.player.companion.state.failed")}</Notice>
        ) : null}
      </>
    );
  } else if (soFar.writing) {
    if (!movie) scope = t("web.player.companion.soFar.writingEpisode");
    else if (splitFilm) scope = t("web.player.companion.soFar.writingPart");
    else scope = t("web.player.companion.soFar.writingMovie");
    body = <Notice busy>{t("web.player.companion.state.preparingSoFar")}</Notice>;
  } else if (soFar.loading) {
    body = <Notice busy>{t("web.player.companion.state.preparingSoFar")}</Notice>;
  } else if (soFar.failed || soFar.refused || section?.state === "failed") {
    body = <Notice>{t("web.player.companion.state.failed")}</Notice>;
  } else if (section?.state === "off") {
    body = <Notice>{t("web.player.companion.state.off")}</Notice>;
  } else if (section?.state === "empty") {
    body = (
      <Notice>
        {section.reason === "no_subtitles"
          ? t("web.player.companion.justSaid.noSubtitles")
          : t("web.player.companion.state.nothingSoFar")}
      </Notice>
    );
  } else {
    body = <Notice>{t("web.player.companion.soFar.notStarted")}</Notice>;
  }

  return (
    <>
      <p className="hud-item-secondary px-4 pb-2">{scope}</p>
      <ScrollFade className="min-h-0 flex-1">{body}</ScrollFade>
      {events.length > 0 ? (
        <div className="hud-item-secondary border-t border-white/10 px-4 pt-2 pb-1">
          <TranslationRow
            section={translated}
            asked={original}
            onAsk={setOriginal}
            arrived={originalRead.data?.so_far !== undefined}
            read={originalRead}
          />
          <p>
            {canSeek
              ? t("web.player.companion.footer.soFar")
              : t("web.player.companion.footer.plain")}
          </p>
          {canSeek ? null : <p>{t("web.player.companion.justSaid.guestNote")}</p>}
        </div>
      ) : null}
    </>
  );
}
