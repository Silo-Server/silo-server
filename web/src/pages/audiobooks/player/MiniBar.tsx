import { useRootHeightProperty } from "@/hooks/useRootHeightProperty";
import { X, Pause, Play, SkipBack, SkipForward } from "lucide-react";
import { useT } from "@/i18n";
import { formatListeningTimeLeft } from "@/lib/audiobooks/duration";
import { SeekBar } from "@/player/components/SeekBar";
import { formatTime } from "@/player/utils/formatTime";
import { ChaptersMenu } from "@/player/components/ChaptersMenu";
import { CircleButton } from "@/player/components/CircleButton";
import { SleepTimerMenu } from "@/player/components/SleepTimerMenu";
import { VolumeControl } from "@/player/components/VolumeControl";
import { CoverExpandTile } from "./CoverExpandTile";
import { PlayerSettingsMenu } from "./PlayerSettingsMenu";
import { AUDIOBOOK_BAR_HEIGHT_PROPERTY } from "./audiobookPlaybackContext";
import { SkipIcon } from "./SkipIcon";
import { SpeedControl } from "./SpeedControl";
import type { AudiobookPlayback } from "./useAudiobookPlayback";
import type { AudiobookPrefs } from "./useAudiobookPrefs";

/** Separator between elapsed and total time; not text, so not translated. */
const TIME_SEPARATOR = "/";
/** Separator between the chapter and the time left in it. */
const CHAPTER_SEPARATOR = "·";

interface MiniBarProps {
  contentId: string;
  title?: string;
  posterUrl?: string;
  playback: AudiobookPlayback;
  prefs: AudiobookPrefs;
  onClose?: () => void;
  onExpand?: () => void;
  /** Focus the expand tile on mount (set once Now Listening has been opened). */
  autoFocusExpand?: boolean;
}

export function MiniBar({
  contentId,
  title,
  posterUrl,
  playback,
  prefs,
  onClose,
  onExpand,
  autoFocusExpand,
}: MiniBarProps) {
  const t = useT();
  // Now Listening unmounts the bar while it covers the page. The height stays
  // published meanwhile, so the padding that clears the bar doesn't drop and
  // pull a page scrolled to its end up under it. AudiobookPlaybackProvider
  // clears it when playback ends.
  const barRef = useRootHeightProperty(AUDIOBOOK_BAR_HEIGHT_PROPERTY, {
    includeBottomInset: true,
    keepAfterUnmount: true,
  });
  const hasChapters = playback.chapters.length > 0;
  const hasNextChapter =
    playback.currentChapter != null && playback.currentChapter.index + 1 < playback.chapters.length;

  // Starts where the shell's sidebar ends. `--app-sidebar-offset` snaps when
  // the sidebar collapses or expands on a title's page, while the sidebar
  // animates; `follows-sidebar-collapse` (app.css) carries the bar's start
  // edge along with the sidebar's instead. The bar is pinned to the sidebar's
  // edge, so the class's default hold (the sidebar's full travel) applies.
  return (
    <div
      ref={barRef}
      className="bg-background follows-sidebar-collapse fixed end-0 bottom-0 z-40 border-t px-3 pt-2 pb-2 shadow-lg sm:px-6"
      style={{ insetInlineStart: "var(--app-sidebar-offset, 0px)" }}
    >
      <SeekBar
        currentTime={playback.currentTime}
        duration={playback.duration}
        buffered={playback.buffered}
        chapters={playback.chapters}
        onSeek={playback.seekTo}
        onSkip={{
          back: () => playback.skip(-prefs.skipBack),
          forward: () => playback.skip(prefs.skipForward),
        }}
      />

      {/* The title and the tools grow equally around the transport, which
          centres it. The tools never shrink below their content: when the row
          can't hold them (a phone always, or a narrow bar beside the sidebar),
          they wrap to a second row instead of drawing over the transport. A
          container query would do this too, but container-type makes the bar
          the containing block of the menus' fixed sheets before Safari 18.4. */}
      <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 sm:gap-x-5">
        <div className="flex min-w-16 flex-1 basis-0 items-center gap-3 sm:min-w-40">
          <CoverExpandTile
            contentId={contentId}
            posterUrl={posterUrl}
            title={title}
            onExpand={onExpand}
            autoFocus={autoFocusExpand}
          />
          <div className="flex min-w-0 flex-col gap-0.5">
            {title ? (
              <div
                className="truncate text-[0.875rem] leading-tight font-semibold tracking-tight sm:text-[0.9375rem]"
                title={title}
              >
                {title}
              </div>
            ) : null}
            {playback.currentChapter ? (
              <div className="text-muted-foreground flex gap-1 text-[0.6875rem] leading-tight">
                <span
                  data-testid="minibar-chapter-title"
                  className="truncate"
                  title={playback.currentChapter.title}
                >
                  {playback.currentChapter.title}
                </span>
                {playback.chapterTimeLeft >= 1 && (
                  <span className="hidden shrink-0 gap-1 sm:flex">
                    <span aria-hidden="true">{CHAPTER_SEPARATOR}</span>
                    {formatListeningTimeLeft(0, playback.chapterTimeLeft)}
                  </span>
                )}
              </div>
            ) : null}
            <div className="text-muted-foreground flex items-center gap-2 text-[0.625rem] leading-tight uppercase">
              <span
                dir="ltr"
                className="font-mono text-[0.6875rem] tracking-[0.12em] normal-case tabular-nums"
              >
                {formatTime(playback.currentTime)}
                <span className="mx-1 opacity-50">{TIME_SEPARATOR}</span>
                {formatTime(playback.duration)}
              </span>
            </div>
          </div>
        </div>

        {/* Transport and time read left to right in every language, like the timeline. */}
        <div dir="ltr" className="flex flex-none items-center justify-center gap-2 sm:gap-3">
          {hasChapters && (
            <span className="hidden sm:contents">
              <CircleButton
                size="sm"
                variant="secondary"
                ariaLabel={t("web.audiobooks.player.previousChapter")}
                title={t("web.audiobooks.player.previousChapterTitle")}
                onClick={playback.prevChapter}
                disabled={!playback.hasFile}
              >
                <SkipBack className="h-4 w-4" strokeWidth={0} fill="currentColor" />
              </CircleButton>
            </span>
          )}

          <CircleButton
            size="sm"
            variant="secondary"
            ariaLabel={t("web.audiobooks.player.skipBack", { seconds: prefs.skipBack })}
            title={t("web.audiobooks.player.skipBackTitle", { seconds: prefs.skipBack })}
            className="group"
            onClick={() => playback.skip(-prefs.skipBack)}
            disabled={!playback.hasFile}
          >
            <SkipIcon direction="back" seconds={prefs.skipBack} />
          </CircleButton>

          <CircleButton
            size="md"
            variant="primary"
            ariaLabel={
              playback.playing ? t("web.audiobooks.player.pause") : t("web.audiobooks.player.play")
            }
            title={
              playback.playing
                ? t("web.audiobooks.player.pauseTitle")
                : t("web.audiobooks.player.playTitle")
            }
            onClick={playback.togglePlay}
            disabled={!playback.hasFile}
            data-paused={!playback.playing}
          >
            {playback.playing ? (
              <Pause className="h-5 w-5" strokeWidth={0} fill="currentColor" />
            ) : (
              // eslint-disable-next-line silo/no-physical-direction -- centres the play triangle, which doesn't mirror
              <Play className="ml-[2px] h-5 w-5" strokeWidth={0} fill="currentColor" />
            )}
          </CircleButton>

          <CircleButton
            size="sm"
            variant="secondary"
            ariaLabel={t("web.audiobooks.player.skipForward", { seconds: prefs.skipForward })}
            title={t("web.audiobooks.player.skipForwardTitle", { seconds: prefs.skipForward })}
            className="group"
            onClick={() => playback.skip(prefs.skipForward)}
            disabled={!playback.hasFile}
          >
            <SkipIcon direction="forward" seconds={prefs.skipForward} />
          </CircleButton>

          {hasChapters && (
            <span className="hidden sm:contents">
              <CircleButton
                size="sm"
                variant="secondary"
                ariaLabel={t("web.audiobooks.player.nextChapter")}
                title={t("web.audiobooks.player.nextChapterTitle")}
                onClick={playback.nextChapter}
                disabled={!playback.hasFile || !hasNextChapter}
              >
                <SkipForward className="h-4 w-4" strokeWidth={0} fill="currentColor" />
              </CircleButton>
            </span>
          )}
        </div>

        <div className="flex min-w-max flex-1 basis-0 items-center justify-end gap-2 max-sm:min-w-0 max-sm:basis-full max-sm:flex-wrap">
          <div className="hidden md:block">
            <VolumeControl
              tone="surface"
              volume={playback.volume}
              muted={playback.muted}
              onVolumeChange={playback.setVolume}
              onMutedChange={playback.setMuted}
            />
          </div>
          <SleepTimerMenu
            setting={playback.sleep.setting}
            remainingMs={playback.sleep.remainingMs}
            endOfChapterAvailable={playback.sleep.endOfChapterAvailable}
            onChange={playback.setSleep}
          />
          {hasChapters && (
            <ChaptersMenu
              chapters={playback.chapters}
              currentTime={playback.currentTime}
              listeningIndex={playback.currentChapter?.index ?? null}
              onSeek={playback.seekTo}
            />
          )}
          <SpeedControl value={playback.rate} onChange={playback.setRate} />
          <PlayerSettingsMenu prefs={prefs} />
          {onClose && (
            <button
              type="button"
              onClick={onClose}
              aria-label={t("web.audiobooks.player.close")}
              className="text-muted-foreground hover:text-foreground rounded p-1.5"
            >
              <X className="h-4 w-4" />
            </button>
          )}
        </div>
      </div>
    </div>
  );
}
