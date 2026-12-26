import { memo, useEffect, useId, useRef } from "react";
import { Link } from "react-router";
import { Clock, Info, Play } from "lucide-react";
import type { TVChannel, TVOnNowItem } from "@/api/v2/tv";
import { Button } from "@/components/ui/button";
import { useAppLanguage, useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { useUnplayable } from "@/lib/tv/unplayable";
import { upcomingMatch } from "@/lib/tv/upcomingMatch";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { ChannelNumber } from "./ChannelNumber";
import { UnplayableMark } from "./UnplayableMark";
import { channelName, watchHref, watchLabel } from "./channelName";
import { useWatchEntry } from "./watchEntry";
import { ChannelActionsMenu } from "./ChannelActionsMenu";
import { FavoriteToggle } from "./FavoriteToggle";
import { describeOnNow } from "./onNowText";
import { ProgramArtwork } from "./ProgramArtwork";
import { ProgramBadge } from "./ProgramBadge";
import { UpcomingMatch } from "./UpcomingMatch";
import { ProgramProgress } from "./ProgramProgress";
import { programTimes } from "./programText";

interface OnNowRowProps {
  item: TVOnNowItem;
  /** Now on the server's clock. */
  nowMs: number;
  timeZone: string;
  onToggleFavorite: (channel: TVChannel) => void;
  onDetails: (item: TVOnNowItem) => void;
  /** Reports the row's element, so the page knows which channels are on screen. */
  observe?: (key: string, element: Element) => () => void;
  className?: string;
}

/**
 * One channel as a line of a list: the dense way through a long lineup. The
 * channel, a small picture, what is on and how long it has left, what follows
 * where there is room, and the same three things a card can do.
 */
export const OnNowRow = memo(function OnNowRow({
  item,
  nowMs,
  timeZone,
  onToggleFavorite,
  onDetails,
  observe,
  className,
}: OnNowRowProps) {
  const watchEntry = useWatchEntry();
  const t = useT();
  useAppLanguage();
  const headingId = useId();
  const rootRef = useRef<HTMLElement>(null);
  const { channel, next } = item;
  const channelId = channel.id;
  useEffect(() => {
    const element = rootRef.current;
    if (!observe || !element) return;
    return observe(channelId, element);
  }, [channelId, observe]);

  const name = channelName(channel);
  const {
    program,
    summary,
    unlisted,
    heading,
    secondLine,
    endMs,
    ended,
    left,
    progress,
    nextHeading,
  } = describeOnNow(t, item, nowMs);
  const unplayable = useUnplayable(channel);
  const match = upcomingMatch(channel, nowMs);
  const plays = program !== undefined || unlisted;

  return (
    <article
      ref={rootRef}
      aria-labelledby={headingId}
      data-channel-color={knownChannelColor(channel.color)}
      className={cn(
        "hover:bg-surface grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 rounded-xl px-2 py-2 [contain-intrinsic-size:auto_4rem] [content-visibility:auto] sm:flex sm:gap-4",
        className,
      )}
    >
      <div className="flex min-w-0 shrink-0 items-center gap-2 sm:w-60 lg:w-64">
        <ChannelBadge
          channel={channel}
          size="sm"
          className={unplayable ? "opacity-50 grayscale" : undefined}
        />
        <p className="flex min-w-0 flex-col text-[0.8125rem] leading-tight font-semibold sm:flex-row sm:items-baseline sm:gap-1.5">
          {/* A column of numbers from tablet width up; over the name, smaller, on a phone. */}
          <ChannelNumber
            number={channel.number}
            aligned
            className="max-sm:min-w-0 max-sm:text-start max-sm:text-xs"
          />
          <span dir="auto" className="truncate">
            {channel.name}
          </span>
        </p>
      </div>

      {program ? (
        <ProgramArtwork
          summary={summary}
          channel={channel}
          image={program.image_url}
          sizes="6rem"
          className={cn(
            "hidden aspect-video w-24 shrink-0 rounded-md md:block",
            unplayable && "opacity-40 grayscale",
          )}
        />
      ) : (
        <div className="hidden aspect-video w-24 shrink-0 md:block" />
      )}

      <div className="col-span-2 row-start-2 min-w-0 flex-1">
        <div className="flex min-w-0 items-center gap-1.5">
          <h3
            id={headingId}
            dir="auto"
            className={cn(
              "truncate text-sm font-semibold",
              unlisted && "font-medium",
              (unlisted || unplayable) && "text-muted-foreground",
            )}
          >
            {heading}
          </h3>
          {program ? <ProgramBadge program={program} onNow={!ended} /> : null}
          <UnplayableMark channel={channel} />
        </div>
        {/* Narrower than the time column: how long is left leads the second line. */}
        {secondLine || left ? (
          <p className="text-secondary-foreground flex min-w-0 gap-1.5 text-xs">
            {left ? (
              <span className="text-foreground shrink-0 font-semibold tabular-nums @min-[50rem]/tv:hidden">
                {left}
              </span>
            ) : null}
            <span dir="auto" className="truncate">
              {secondLine}
            </span>
          </p>
        ) : null}
        {program && !ended ? (
          <ProgramProgress
            title={heading}
            value={progress}
            endMs={endMs}
            nowMs={nowMs}
            className="bg-muted-foreground/25 mt-1.5 max-w-56 @min-[50rem]/tv:hidden"
            fillClassName="bg-[var(--channel-accent,var(--primary))]"
          />
        ) : null}
        {match ? (
          <UpcomingMatch
            channel={channel}
            match={match}
            nowMs={nowMs}
            timeZone={timeZone}
            className="mt-1.5 w-fit max-w-full py-1.5"
          />
        ) : null}
      </div>

      <div className="hidden w-44 shrink-0 @min-[50rem]/tv:block">
        {program ? (
          <>
            <p className="text-secondary-foreground flex items-baseline justify-between gap-2 text-xs tabular-nums">
              <span className="truncate">
                {t("web.tv.cell.timeRange", programTimes(program, timeZone))}
              </span>
              {left ? <span className="text-foreground shrink-0 font-semibold">{left}</span> : null}
            </p>
            {ended ? null : (
              <ProgramProgress
                title={heading}
                value={progress}
                endMs={endMs}
                nowMs={nowMs}
                className="bg-muted-foreground/25 mt-1.5"
                fillClassName="bg-[var(--channel-accent,var(--primary))]"
              />
            )}
          </>
        ) : unlisted ? null : (
          <p className="text-secondary-foreground text-xs">{t("web.tv.onNow.offAir")}</p>
        )}
      </div>

      <p className="text-secondary-foreground hidden w-52 min-w-0 shrink-0 text-xs xl:block">
        {next && nextHeading ? (
          <>
            <span className="flex gap-1.5 truncate">
              <span>{t("web.tv.onNow.upNext")}</span>
              <span className="tabular-nums">
                {formatTime(next.program.start_at, { timeZone })}
              </span>
            </span>
            <span dir="auto" className="text-foreground block truncate font-semibold">
              {nextHeading}
            </span>
          </>
        ) : unlisted ? null : (
          <span className="block truncate">{t("web.tv.onNow.nothingNext")}</span>
        )}
      </p>

      <div className="col-start-2 row-start-1 flex shrink-0 items-center gap-0.5">
        <ChannelActionsMenu channel={channel} className="size-8 rounded-full max-lg:size-8" />
        <FavoriteToggle
          channel={channel}
          onToggle={() => onToggleFavorite(channel)}
          className="text-secondary-foreground hover:bg-accent size-8 sm:size-9"
        />
        {program ? (
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="rounded-full max-sm:size-8"
            aria-label={t("web.tv.onNow.detailsOf", { title: heading })}
            title={t("web.tv.onNow.details")}
            onClick={() => onDetails(item)}
          >
            <Info aria-hidden="true" />
          </Button>
        ) : null}
        <Button asChild variant="secondary" size="icon" className="rounded-full max-sm:size-8">
          <Link
            to={watchHref(channel)}
            {...watchEntry}
            aria-label={watchLabel(t, name, unplayable)}
            title={
              !plays && item.reason === "no_program" && channel.mode !== "live"
                ? t("web.tv.player.nothingPlaying.body")
                : watchLabel(t, name, unplayable)
            }
          >
            {plays ? (
              <Play className="fill-current" aria-hidden="true" />
            ) : (
              <Clock aria-hidden="true" />
            )}
          </Link>
        </Button>
      </div>
    </article>
  );
});
