import { useCallback, useState, type ReactNode } from "react";

import { CompanionButton } from "./CompanionButton";
import { CompanionPanel, type CompanionTab } from "./CompanionPanel";
import { PauseCard } from "./PauseCard";
import { StartChip } from "./StartChip";
import { SO_FAR_FLOOR_SECONDS, usePausePoint } from "./usePausePoint";
import type { PauseReceipt } from "./usePlayStarted";
import { recapStartKey } from "./useRecapStart";
import { useSoFar } from "./useSoFar";
import { useRequestRecord } from "./useTranslationStart";
import {
  useWatchCompanionCapability,
  useWatchCompanionRead,
  writerLost,
  type RecapKind,
} from "./useWatchCompanion";

interface UseCompanionOptions {
  /** The movie or episode playing; the companion is absent without it. */
  contentId: string | undefined;
  /** The file playing. */
  fileId: number | null | undefined;
  /** The playhead, in seconds from the start of the video. */
  currentTime: number;
  /** The active subtitle track's language, when a text track is on. */
  subtitleLanguage: string | undefined;
  /** False for a Watch Party guest, who cannot seek. */
  canReplay: boolean;
  /** Seeks the player to a position in the file, in seconds. */
  onReplay: (seconds: number) => void;
  /** False while the player is minimized or in the corner. */
  enabled: boolean;
  /** The playback attempt the viewer is playing in; recaps are asked for in its name. */
  attemptId?: string | null;
  /** Whether the server has accepted the first report of play for this attempt. */
  playStarted?: boolean;
  /** True while a skip pill, the marker editor or the corner player shows: the start chip waits. */
  overlayShowing?: boolean;
  /** Whether the video is paused now. */
  paused?: boolean;
  /** The number of the pause the player began last; a pause is numbered before its progress report is sent. */
  pauseId?: number;
  /** The last progress report the server accepted, when it said the video was paused. */
  pauseReceipt?: PauseReceipt | null;
  /** True while the file playing is one part of a film split across files. */
  splitFilm?: boolean;
}

/**
 * The places the player shows Watch Companion: a control-bar button, a panel
 * beside the picture, the pause card, and, when the server writes recaps, the
 * start chip. All are absent until the server says the companion is available
 * to this viewer. Without recaps (no text provider, a granted app, a library
 * that is off, which the recap sections report as `off`, or one whose state the
 * read has not yet answered) the panel and the card hold "Just said" alone.
 *
 * "Just said" reads the lines before one playhead, taken when the panel opens
 * or the tab is chosen. Replaying a line moves the playhead, and the list
 * stays as it was until the viewer opens the panel or the tab again. The pause
 * card and "So far" belong to the point of the last sustained pause, and stay
 * as they were until the viewer pauses somewhere else.
 */
export function useCompanion({
  contentId,
  fileId,
  currentTime,
  subtitleLanguage,
  canReplay,
  onReplay,
  enabled,
  attemptId,
  playStarted = false,
  overlayShowing = false,
  paused = false,
  pauseId = 0,
  pauseReceipt = null,
  splitFilm = false,
}: UseCompanionOptions): {
  button: ReactNode;
  panel: ReactNode;
  chip: ReactNode;
  card: ReactNode;
  /** True while the panel is open: the Watch Party card, which sits where the panel's title is, stands aside. */
  open: boolean;
} {
  const capability = useWatchCompanionCapability(enabled && contentId !== undefined);
  const available = capability.data?.state === "available" && capability.data.allowed;
  const recapsOffered = available && capability.data?.recaps === true;
  // The server offers recaps to the viewer, but a library that is off (or not opted in) answers
  // every section `off`: only Just said works there. The read is the chip's, so it costs no request.
  // Recaps wait for that answer: while the read is pending or has failed, the library may be off,
  // and a recap asked of it is refused with 409. A cached answer from an earlier visit is no answer:
  // an admin may have opted the library out since. The read starts afresh (`revalidate`), and only a
  // read that finished since this player began it (`isFetchedAfterMount`) and did not fail answers.
  // Another file is another timeline: its answer, its panel and its chip start over.
  const fileKey = `${contentId ?? ""}:${fileId ?? ""}`;
  const sections = useWatchCompanionRead({
    contentId: contentId ?? "",
    fileId: fileId ?? 0,
    openLastSeason: false,
    enabled: recapsOffered && contentId !== undefined && fileId != null,
    revalidate: true,
  });
  const answer =
    sections.data !== undefined && sections.isFetchedAfterMount && !sections.isError
      ? sections.data
      : undefined;
  const answeredOn =
    answer && !(answer.previously.state === "off" && answer.last_season.state === "off");
  // The last answer decides, so a later poll that fails (a node restarting while a recap is being
  // written) leaves recaps as they were, and the chip stays mounted. A later answer, `off`
  // included, replaces it.
  // The server says `not_an_episode` for a movie.
  const answeredMovie =
    answer?.previously.state === "empty" && answer.previously.reason === "not_an_episode";
  const [answered, setAnswered] = useState<{ key: string; on: boolean; movie: boolean } | null>(
    null,
  );
  if (answeredOn !== undefined && (answered?.key !== fileKey || answered.on !== answeredOn)) {
    setAnswered({ key: fileKey, on: answeredOn, movie: answeredMovie });
  }
  const libraryOn = answered?.key === fileKey && answered.on;
  const recaps = recapsOffered && libraryOn;
  // Kept here, not in the chip or the panel: they unmount while the player is minimized or the
  // panel is closed, and a request already sent for this attempt is not sent again.
  const claim = useRequestRecord();
  const [refused, setRefused] = useState<ReadonlySet<string>>(new Set());
  const onRefused = useCallback(
    (key: string) => setRefused((current) => new Set(current).add(key)),
    [],
  );
  const [accepted, setAccepted] = useState<ReadonlyMap<string, number>>(new Map());
  const onAccepted = useCallback(
    (key: string, acceptedAt: number) =>
      setAccepted((current) => new Map(current).set(key, acceptedAt)),
    [],
  );
  // A recap asked for that will not be written: the server refused it, or its writer is gone.
  const unwritable = (kind: RecapKind) => {
    const key = recapStartKey(attemptId, fileId, kind);
    return (
      refused.has(key) ||
      writerLost(sections.data?.[kind], sections.dataUpdatedAt, accepted.get(key))
    );
  };

  const [open, setOpen] = useState(false);
  const [tab, setTab] = useState<CompanionTab>("justSaid");
  const [point, setPoint] = useState(0);
  const [lastSeasonOpen, setLastSeasonOpen] = useState(false);

  const pause = usePausePoint({ resetKey: fileKey, paused, pauseId, receipt: pauseReceipt });
  const soFar = useSoFar({ contentId, fileId, attemptId, point: pause.point, recaps });
  const [openedFor, setOpenedFor] = useState(fileKey);
  if (openedFor !== fileKey) {
    setOpenedFor(fileKey);
    setOpen(false);
    setLastSeasonOpen(false);
  }

  const close = useCallback(() => setOpen(false), []);
  const toggle = () => {
    if (!open) setPoint(Math.floor(currentTime));
    setOpen(!open);
  };
  const selectTab = (next: CompanionTab) => {
    if (next === "justSaid" && tab !== "justSaid") setPoint(Math.floor(currentTime));
    setTab(next);
  };
  // The chip opens the panel on "Previously on"; the premiere chip names last
  // season, so it opens that group too.
  const openFromChip = (target: "previously" | "last_season") => {
    setPoint(Math.floor(currentTime));
    setTab("previously");
    if (target === "last_season") setLastSeasonOpen(true);
    setOpen(true);
  };

  // The card says what a sustained pause is for, so it opens on the point of
  // that pause; the panel and the chip it covers wait for it to go.
  const openFromCard = (target: CompanionTab, lastSeason: boolean) => {
    setPoint(pause.point ?? Math.floor(currentTime));
    setTab(target);
    if (lastSeason) setLastSeasonOpen(true);
    setOpen(true);
  };
  const cardShowing =
    pause.holding &&
    !pause.dismissed &&
    pause.point !== null &&
    pause.point >= SO_FAR_FLOOR_SECONDS &&
    !open;

  if (!enabled || !available || contentId === undefined || fileId == null) {
    return { button: undefined, panel: null, chip: null, card: null, open: false };
  }
  return {
    button: <CompanionButton open={open} onClick={toggle} />,
    panel: (
      <CompanionPanel
        open={open}
        tab={tab}
        onTabChange={selectTab}
        onClose={close}
        justSaid={{ contentId, fileId, at: point, language: subtitleLanguage }}
        canReplay={canReplay}
        onReplay={onReplay}
        recap={
          recaps
            ? {
                attemptId,
                lastSeasonOpen,
                onLastSeasonOpenChange: setLastSeasonOpen,
                soFar,
                openedAt: point,
                splitFilm,
                movie: answered?.movie === true,
                previouslyRefused: unwritable("previously"),
                lastSeasonRefused: unwritable("last_season"),
                claim,
              }
            : null
        }
      />
    ),
    chip: recaps ? (
      <StartChip
        contentId={contentId}
        fileId={fileId}
        attemptId={attemptId}
        playStarted={playStarted}
        currentTime={currentTime}
        covered={open || overlayShowing || cardShowing}
        onOpen={openFromChip}
        onAccepted={onAccepted}
        onRefused={onRefused}
        claim={claim}
      />
    ) : null,
    card:
      cardShowing && pause.point !== null ? (
        <PauseCard
          justSaid={{ contentId, fileId, at: pause.point, language: subtitleLanguage }}
          soFar={soFar}
          onOpen={openFromCard}
          onClose={pause.dismiss}
        />
      ) : null,
    open,
  };
}
