import "@/styles/player-hud.css";
import { ScrollText } from "lucide-react";
import type { TVChannel, TVProgram } from "@/api/v2/tv";
import { useAppLanguage, useT } from "@/i18n";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { titleWithYear } from "@/lib/tv/onNow";
import { useServerNow } from "@/hooks/useServerNow";
import { ChannelBadge } from "./ChannelBadge";
import { ChannelNumber } from "./ChannelNumber";
import { SEPARATOR } from "./channelName";
import { ProgramBadge } from "./ProgramBadge";
import { episodeLine, programTimes, startTime } from "./programText";
import { TimeLeft } from "./TimeLeft";

/** The program that follows the one the channel shows. */
export interface ChannelHudNext {
  program: TVProgram;
  /** Its release year, or its series' own, where a read gave one. */
  year?: number;
  startMs: number;
}

interface ChannelHudProps {
  channel: Pick<TVChannel, "name" | "number" | "color" | "logo_url">;
  /** What the channel shows; none where no guide says. */
  program?: TVProgram;
  /** Its release year, or its series' own, where a read gave one. */
  year?: number;
  /** What follows it, when a read names it. */
  next: ChannelHudNext | null;
  /** The zone the channel's times are shown in. */
  timeZone: string;
  /** That zone in a few letters, written after the program's times. */
  zoneLabel?: string;
  /** Opens the details of what is on; without it no button is drawn. */
  onDetails?: () => void;
}

/**
 * The head of the player's bottom controls while a channel plays, in the
 * library player's order: what is on is the title, the channel (its logo,
 * number and name) stands above it as the title's eyebrow, the times, the
 * episode and what is left of it follow in the meta line, and what comes
 * next is one quiet line under that. One place says all of it, in one time
 * zone.
 */
export function ChannelHud({
  channel,
  program,
  year,
  next,
  timeZone,
  zoneLabel,
  onDetails,
}: ChannelHudProps) {
  const t = useT();
  // Times come from a plain helper; follow language and clock-format changes.
  useAppLanguage();
  const nowMs = useServerNow();
  const episode = program ? episodeLine(t, program) : "";
  const endMs = program ? Date.parse(program.end_at) : 0;
  const nextEpisode = next ? episodeLine(t, next.program) : "";
  const nextProgramTitle = next ? titleWithYear(next.program.title, next.year) : "";
  const nextTitle = nextEpisode ? nextProgramTitle + SEPARATOR + nextEpisode : nextProgramTitle;

  return (
    <div
      data-testid="channel-hud"
      data-channel-color={knownChannelColor(channel.color)}
      className="hud flex min-w-0 items-center gap-3 sm:gap-4"
    >
      <ChannelBadge
        channel={channel}
        size="lg"
        className="size-12 rounded-xl text-sm max-sm:size-10 max-sm:rounded-lg max-sm:text-xs"
      />
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <p
          data-testid="channel-hud-name"
          className="flex min-w-0 items-baseline gap-2 text-[0.8125rem] font-semibold text-[var(--hud-ash)]"
        >
          <ChannelNumber
            number={channel.number}
            className="min-w-0 text-[0.8125rem] leading-[inherit] text-[var(--hud-paper)]"
          />
          <span dir="auto" className="min-w-0 truncate">
            {channel.name}
          </span>
        </p>
        {program ? (
          <>
            <div className="flex min-w-0 items-center gap-2">
              <h2 dir="auto" className="hud-title bidi-text truncate">
                {titleWithYear(program.title, year)}
              </h2>
              <ProgramBadge program={program} onNow={nowMs < endMs} overPicture />
            </div>
            <p className="hud-meta">
              <span className="shrink-0 tabular-nums">
                {t("web.tv.cell.timeRange", programTimes(program, timeZone))}
                {zoneLabel ? <span data-testid="channel-hud-zone"> {zoneLabel}</span> : null}
              </span>
              {episode ? (
                <>
                  <span aria-hidden="true" className="hud-dot" />
                  <span dir="auto" className="min-w-0 truncate">
                    {episode}
                  </span>
                </>
              ) : null}
              {nowMs < endMs ? (
                <>
                  <span aria-hidden="true" className="hud-dot max-sm:hidden" />
                  <TimeLeft
                    endMs={endMs}
                    nowMs={nowMs}
                    className="shrink-0 tabular-nums max-sm:hidden"
                  />
                </>
              ) : null}
            </p>
          </>
        ) : (
          <h2 className="hud-title text-[var(--hud-ash)]">{t("tv.guide.noListings")}</h2>
        )}
        {program && next ? (
          <p className="mt-1 flex min-w-0 items-baseline gap-2 text-xs text-[var(--hud-ash)]">
            <span className="shrink-0 font-semibold text-[var(--hud-paper)]">
              {t("web.tv.onNow.upNext")}
            </span>
            <span className="shrink-0 tabular-nums">
              {startTime(next.startMs, Date.parse(next.program.end_at), timeZone)}
            </span>
            <span dir="auto" className="min-w-0 truncate">
              {nextTitle}
            </span>
          </p>
        ) : null}
      </div>
      {program && onDetails ? (
        <button
          type="button"
          className="hud-icon-btn pointer-events-auto self-end"
          data-action="details"
          aria-haspopup="dialog"
          aria-label={t("web.tv.detail.title")}
          title={t("web.tv.detail.title")}
          onClick={onDetails}
        >
          <ScrollText aria-hidden="true" />
        </button>
      ) : null}
    </div>
  );
}
