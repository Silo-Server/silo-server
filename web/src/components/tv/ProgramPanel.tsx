import { useTVProgram } from "@/hooks/queries/tv";
import { useEffect, useState, type ReactNode } from "react";
import type { TVChannel } from "@/api/v2/tv";
import { useAppLanguage, useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { programHeading, progressThrough } from "@/lib/tv/onNow";
import { formatGuideDay } from "@/lib/tv/timeZone";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { channelName, SEPARATOR } from "./channelName";
import { FavoriteToggle } from "./FavoriteToggle";
import type { PanelData } from "./panelData";
import { ProgramArtwork } from "./ProgramArtwork";
import { ProgramCredits } from "./ProgramCredits";
import { ProgramActions, ProgramChips, ProgramDates } from "./ProgramFacts";
import { ProgramProgress } from "./ProgramProgress";
import { ProgramDescription } from "./ProgramDescription";
import { averageLength, clockTimes, episodeLine, overviewText, slotLength } from "./programText";
import { TimeLeft } from "./TimeLeft";

interface ProgramPanelProps {
  panel: PanelData;
  /** Now on the server's clock. */
  nowMs: number;
  timeZone: string;
  /** Absent where the channel cannot be marked: no star is drawn. */
  onToggleFavorite?: (channel: TVChannel) => void;
  /** The channel is playing behind the panel. */
  watching?: boolean;
  headingId?: string;
  /** The control that closes the panel, placed over the picture's corner. */
  close?: ReactNode;
  /** Shown under everything else: a hint, for one. */
  footer?: ReactNode;
  /**
   * "card" puts the picture beside the title instead of over it: the same
   * details, low enough to stand above or below a row of the guide.
   */
  layout?: "panel" | "card";
  className?: string;
}

/** How long a selection must rest on a programme before its own read is asked for. */
export const PROGRAM_READ_REST_MS = 200;

/** `value` once it has stayed the same for a moment; undefined while it is changing. */
function useSettled<T>(value: T): T | undefined {
  const [settled, setSettled] = useState(value);
  useEffect(() => {
    if (Object.is(value, settled)) return;
    const timer = setTimeout(() => setSettled(value), PROGRAM_READ_REST_MS);
    return () => clearTimeout(timer);
  }, [value, settled]);
  return Object.is(value, settled) ? settled : undefined;
}

/**
 * More about one program: its picture, when and where it is on, what it is,
 * and what follows it on the channel. The Full Guide shows it beside the grid
 * and both views show it in a sheet; the player shows it beside the picture.
 * It opens with what the page already holds, and the program's own read adds
 * the rest: its whole description, who is in it and when it first aired.
 */
export function ProgramPanel({
  panel,
  nowMs,
  timeZone,
  onToggleFavorite,
  watching,
  headingId,
  close,
  footer,
  layout = "panel",
  className,
}: ProgramPanelProps) {
  const t = useT();
  // Times and durations come from plain helpers; follow language changes.
  useAppLanguage();
  const { channel, blockCount, playing, startMs, endMs, upNext } = panel;
  // The panel beside the grid follows the selection: while it moves from
  // cell to cell (an arrow key held down) nothing is asked, and the read is
  // for the program it comes to rest on. A panel that has just opened asks at once.
  const own = useTVProgram(useSettled(panel.program?.id)).data;
  // What the page holds is the newer of the two: the read only adds to it.
  const program = panel.program && { ...own, ...panel.program };
  const summary = panel.summary ?? own?.summary;
  const isBlock = blockCount !== undefined;
  const scheduled = program !== undefined || isBlock;
  // On now while it runs: a program that ended while the next read is on its
  // way (or failed) is not shown as live with a minute left.
  const onNow = panel.onNow && scheduled && startMs <= nowMs && nowMs < endMs;
  const blockTitle = (count: number) => t("web.tv.block.count", { count });
  const heading = program
    ? // A guide's year is the episode's, which its air date says in full.
      programHeading(program.air_date ? { title: program.title } : program, summary)
    : isBlock
      ? blockTitle(blockCount)
      : t(panel.unlisted ? "tv.guide.noListings" : "web.tv.cell.unavailable");
  // What is playing in a block on air, once the page knows.
  const playingNow = isBlock && onNow && playing ? playing : null;
  const playingEndMs = playingNow ? Date.parse(playingNow.program.end_at) : 0;
  const namesPlaying = playingNow !== null && nowMs < playingEndMs;
  const episode = program ? episodeLine(t, program, summary) : "";
  // A library title brings a shortened overview with it, shown until the whole text is read.
  const about = (program?.description ?? "").trim() || overviewText(summary?.overview);
  const name = channelName(channel);
  // When what follows starts: to the minute, or to the second where two of
  // them start inside one minute (short clips), so no time is said twice.
  const minutes = upNext.map((next) => formatTime(next.startMs, { timeZone }));
  const upNextTimes =
    new Set(minutes).size === minutes.length
      ? minutes
      : upNext.map((next) => formatTime(next.startMs, { timeZone, second: "2-digit" }));

  const card = layout === "card";
  const artwork = (
    <ProgramArtwork
      summary={summary}
      channel={channel}
      image={program?.image_url}
      sizes={card ? "11rem" : "(min-width: 1024px) 28rem, 100vw"}
      className={card ? "aspect-video w-44 shrink-0 self-start rounded-lg" : "aspect-video w-full"}
    />
  );
  const header = (
    <>
      <p className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5 text-sm">
        {onNow ? (
          <span className="bg-destructive-fill text-destructive-foreground inline-flex items-center gap-1.5 rounded-full px-2.5 py-1 text-[0.6875rem] leading-none font-bold tracking-wide uppercase">
            <span
              aria-hidden="true"
              className="size-1.5 animate-pulse rounded-full bg-current motion-reduce:animate-none"
            />
            {t("web.tv.detail.onNow")}
          </span>
        ) : null}
        {/* The star is the channel's, not the program's: it goes where its name does. */}
        <span className="inline-flex max-w-full min-w-0 items-center gap-2">
          <ChannelBadge channel={channel} size="sm" />
          <span dir="auto" className="text-foreground min-w-0 truncate font-semibold">
            {name}
          </span>
          {onToggleFavorite ? (
            <FavoriteToggle
              channel={channel}
              onToggle={() => onToggleFavorite(channel)}
              className="hover:bg-accent hover:text-foreground -my-1 -ms-1 size-8"
            />
          ) : null}
        </span>
        {scheduled && (
          <span className="tabular-nums">
            {onNow ? null : formatGuideDay(startMs, timeZone, "short") + SEPARATOR}
            {t("web.tv.cell.timeRange", clockTimes(startMs, endMs, timeZone))}
          </span>
        )}
      </p>

      <div className="min-w-0">
        <h2 id={headingId} dir="auto" className="bidi-text text-xl leading-snug font-bold">
          {heading}
        </h2>
        {episode ? (
          <p dir="auto" className="text-muted-foreground mt-0.5 text-sm">
            {episode}
          </p>
        ) : null}
      </div>
    </>
  );
  return (
    <div
      data-channel-color={knownChannelColor(channel.color)}
      className={cn("flex min-w-0 flex-col", className)}
    >
      {card ? null : (
        <div className="relative shrink-0">
          {artwork}
          {close ? <div className="absolute end-3 top-3 z-10">{close}</div> : null}
        </div>
      )}
      <div className={cn("flex flex-col", card ? "gap-3 p-4" : "gap-3.5 p-4 sm:p-5")}>
        {card ? (
          <div className="flex min-w-0 gap-4">
            {artwork}
            <div className="flex min-w-0 flex-1 flex-col gap-2">{header}</div>
          </div>
        ) : (
          header
        )}

        <ProgramActions
          channel={channel}
          onNow={onNow}
          scheduled={scheduled}
          watching={watching}
          mediaItemId={program?.media_item_id}
        />

        {program ? <ProgramChips onNow={onNow} program={program} summary={summary} /> : null}
        {program ? <ProgramDates program={program} /> : null}

        {isBlock ? (
          <div
            data-testid="panel-block"
            className="flex flex-col gap-2 rounded-xl border border-[color-mix(in_srgb,var(--channel-accent,var(--muted-foreground))_35%,var(--border))] bg-[color-mix(in_srgb,var(--channel-tile,var(--muted-foreground))_10%,transparent)] px-3 py-2.5"
          >
            <ul className="text-secondary-foreground flex list-none flex-wrap gap-x-4 gap-y-1 text-xs tabular-nums">
              <li>{slotLength(startMs, endMs)}</li>
              <li>
                {t("web.tv.block.average", {
                  time: averageLength(t, endMs - startMs, blockCount),
                })}
              </li>
            </ul>
            {playingNow && namesPlaying ? (
              <p className="flex min-w-0 flex-wrap items-baseline gap-x-1.5 text-sm">
                <span className="text-muted-foreground shrink-0">
                  {t("web.tv.block.playingNow")}
                </span>
                <span dir="auto" className="min-w-0 truncate font-semibold">
                  {programHeading(playingNow.program, playingNow.summary)}
                </span>
                <TimeLeft
                  endMs={playingEndMs}
                  nowMs={nowMs}
                  className="text-muted-foreground shrink-0 text-xs tabular-nums"
                />
              </p>
            ) : null}
          </div>
        ) : null}

        {onNow ? (
          <div className="flex items-center gap-3">
            <ProgramProgress
              title={heading}
              value={progressThrough(startMs, endMs, nowMs)}
              endMs={endMs}
              nowMs={nowMs}
              className="bg-muted-foreground/25 flex-1"
              fillClassName="bg-[var(--channel-accent,var(--primary))]"
            />
            <TimeLeft
              endMs={endMs}
              nowMs={nowMs}
              className="text-muted-foreground shrink-0 text-xs font-medium tabular-nums"
            />
          </div>
        ) : null}

        {program ? (
          about ? (
            <ProgramDescription key={program.id} text={about} />
          ) : null
        ) : (
          <p className="text-muted-foreground text-sm leading-relaxed">
            {/* Watching is how to see what plays, unless the panel names it. */}
            {panel.unlisted
              ? t("tv.detail.noListingsBody")
              : !isBlock
                ? panel.onNow && channel.mode !== "live"
                  ? t("web.tv.player.nothingPlaying.body")
                  : t("web.tv.detail.nothingScheduled")
                : namesPlaying
                  ? t("web.tv.block.aboutNamed")
                  : t("web.tv.block.about")}
          </p>
        )}

        {/* Its own key: closed again for each programme, apart from the description. */}
        {program ? (
          <ProgramCredits key={`credits-${program.id}`} credits={program.credits} />
        ) : null}

        {upNext.length > 0 ? (
          <div className="border-border border-t pt-3.5">
            <h3 className="text-muted-foreground text-[0.6875rem] font-semibold tracking-wider uppercase">
              {t(scheduled && !onNow ? "web.tv.detail.afterThis" : "web.tv.detail.upNext", {
                channel: name,
              })}
            </h3>
            <ul className="mt-2 list-none space-y-1.5">
              {upNext.map((next, index) => (
                <li key={next.key} className="flex min-w-0 items-baseline gap-3 text-sm">
                  <span className="text-muted-foreground w-[4.75rem] shrink-0 text-xs tabular-nums">
                    {upNextTimes[index]}
                  </span>
                  <span dir="auto" className="min-w-0 truncate font-semibold">
                    {next.program
                      ? programHeading(next.program, next.summary)
                      : blockTitle(next.blockCount)}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        ) : null}

        {footer}
      </div>
    </div>
  );
}
