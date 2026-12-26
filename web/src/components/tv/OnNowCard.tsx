import { memo, useEffect, useId, useRef } from "react";
import { Link } from "react-router";
import { CircleOff, Info, Play } from "lucide-react";
import type { TVChannel, TVOnNowItem } from "@/api/v2/tv";
import { useClampCut } from "@/hooks/useClampCut";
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

/** Text drawn over artwork: the backing under it is dark on every theme. */
const ON_ART_CHIP =
  "inline-flex items-center rounded-full bg-black/70 px-2.5 py-1 text-xs leading-none font-bold text-white tabular-nums";

interface OnNowCardProps {
  item: TVOnNowItem;
  /** Now on the server's clock. */
  nowMs: number;
  timeZone: string;
  onToggleFavorite: (channel: TVChannel) => void;
  /** Opens the program's details; a card without it has no details button. */
  onDetails?: (item: TVOnNowItem) => void;
  /** Reports the card's element, so the page knows which channels are on screen. */
  observe?: (key: string, element: Element) => () => void;
  /** The key the card is observed under; a channel drawn twice needs two. */
  observeKey?: string;
  className?: string;
}

/**
 * One channel as a card, the way the home page draws a title: its picture,
 * with no frame around the card, then the channel, what it shows and what
 * follows. The picture is the way in: it is the link that watches the
 * channel, with one quiet play mark instead of a button of its own. A channel
 * with nothing to play keeps its place, in a plainly inactive state that says
 * why.
 */
export const OnNowCard = memo(function OnNowCard({
  item,
  nowMs,
  timeZone,
  onToggleFavorite,
  onDetails,
  observe,
  observeKey,
  className,
}: OnNowCardProps) {
  const watchEntry = useWatchEntry();
  const t = useT();
  // Times and durations come from plain helpers; follow language changes.
  useAppLanguage();
  const headingId = useId();
  const rootRef = useRef<HTMLElement>(null);
  const { channel, next } = item;
  const key = observeKey ?? channel.id;
  useEffect(() => {
    const element = rootRef.current;
    if (!observe || !element) return;
    return observe(key, element);
  }, [key, observe]);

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
  // A channel without listings plays like any other: its own colors stand in for a picture.
  const plays = program !== undefined || unlisted;
  const titleRef = useClampCut<HTMLHeadingElement>(heading);

  return (
    <article
      ref={rootRef}
      aria-labelledby={headingId}
      data-channel-color={knownChannelColor(channel.color)}
      className={cn(
        "@container/card flex w-full min-w-0 flex-col [contain-intrinsic-size:auto_var(--on-now-card-height,19rem)] [content-visibility:auto]",
        className,
      )}
    >
      <div className="group/art relative aspect-video overflow-hidden rounded-xl">
        {plays ? (
          <ProgramArtwork
            summary={summary}
            channel={channel}
            image={program?.image_url}
            className={cn("size-full", unplayable && "opacity-40 grayscale")}
          />
        ) : (
          <div className="text-muted-foreground bg-surface flex size-full items-center justify-center bg-[repeating-linear-gradient(135deg,transparent_0_9px,var(--border)_9px_10px)]">
            <CircleOff aria-hidden="true" className="size-7" />
          </div>
        )}
        {/* The picture watches the channel: the card's one way in. */}
        <Link
          to={watchHref(channel)}
          {...watchEntry}
          aria-label={watchLabel(t, name, unplayable)}
          title={
            !plays && item.reason === "no_program" && channel.mode !== "live"
              ? t("web.tv.player.nothingPlaying.body")
              : undefined
          }
          className="group/link focus-visible:ring-ring absolute inset-0 rounded-xl outline-none focus-visible:ring-2 focus-visible:ring-inset"
        >
          {plays && !unplayable ? (
            <span
              aria-hidden="true"
              className="absolute end-2.5 bottom-3.5 flex size-9 items-center justify-center rounded-full bg-black/60 text-white transition-[transform,background-color] duration-150 group-hover/art:scale-110 group-hover/art:bg-white group-hover/art:text-black group-focus-visible/link:bg-white group-focus-visible/link:text-black motion-reduce:transition-none motion-reduce:group-hover/art:scale-100"
            >
              <Play className="size-4 fill-current" />
            </span>
          ) : null}
        </Link>
        <div className="pointer-events-none absolute inset-x-0 top-0 flex items-start justify-between gap-2 p-2.5">
          {/* A program that has just ended has no time left to show until the
              next read answers: no chip, not an empty one. */}
          {unplayable ? (
            <UnplayableMark channel={channel} className={cn(ON_ART_CHIP, "border-transparent")} />
          ) : plays && !left ? (
            <span />
          ) : (
            <span className={ON_ART_CHIP}>{plays ? left : t("web.tv.onNow.offAir")}</span>
          )}
          <div className="flex gap-1.5">
            <ChannelActionsMenu
              channel={channel}
              className="pointer-events-auto size-8 rounded-full bg-black/70 text-white hover:bg-black/85 hover:text-white max-lg:size-8"
            />
            <FavoriteToggle
              channel={channel}
              onToggle={() => onToggleFavorite(channel)}
              className="pointer-events-auto size-8 bg-black/70 text-white hover:bg-black/85"
            />
          </div>
        </div>
        {program && !ended ? (
          <ProgramProgress
            title={heading}
            value={progress}
            endMs={endMs}
            nowMs={nowMs}
            className="pointer-events-none absolute inset-x-0 bottom-0 rounded-none bg-black/55"
            fillClassName="rounded-none bg-[var(--channel-accent,var(--primary))]"
          />
        ) : null}
      </div>

      <div className="flex min-w-0 flex-col px-0.5 pt-2.5">
        <div className="flex min-w-0 items-center gap-2">
          <ChannelBadge channel={channel} size="sm" className="size-6 text-[0.5625rem]" />
          <p className="text-muted-foreground flex min-w-0 flex-1 items-baseline gap-1.5 text-[0.8125rem] font-semibold">
            <ChannelNumber number={channel.number} className="min-w-0 text-[0.8125rem]" />
            <span dir="auto" className="text-foreground truncate">
              {channel.name}
            </span>
          </p>
          {program && onDetails ? (
            <button
              type="button"
              aria-label={t("web.tv.onNow.detailsOf", { title: heading })}
              onClick={() => onDetails(item)}
              className="bg-secondary text-secondary-foreground hover:bg-accent focus-visible:ring-ring inline-flex min-h-8 max-w-[45%] shrink-0 items-center gap-1.5 rounded-full px-2.5 text-xs font-semibold outline-none focus-visible:ring-2"
            >
              <Info aria-hidden="true" className="size-3.5 shrink-0" />
              <span className="truncate @max-[16rem]/card:sr-only">
                {t("web.tv.onNow.details")}
              </span>
            </button>
          ) : null}
        </div>
        <h3
          ref={titleRef}
          dir="auto"
          className={cn(
            "bidi-text mt-1 line-clamp-2 text-base leading-snug font-semibold",
            unlisted && "text-sm font-medium",
            (unlisted || unplayable) && "text-muted-foreground",
          )}
          title={heading}
        >
          {/* The card is named by the title alone, without the mark. */}
          <span id={headingId}>{heading}</span>
          {program ? (
            <ProgramBadge program={program} onNow={!ended} className="ms-1.5 align-[0.125em]" />
          ) : null}
        </h3>
        {secondLine ? (
          <p
            dir="auto"
            className="bidi-text text-secondary-foreground mt-0.5 truncate text-[0.8125rem]"
          >
            {secondLine}
          </p>
        ) : null}
        {match ? (
          <UpcomingMatch
            channel={channel}
            match={match}
            nowMs={nowMs}
            timeZone={timeZone}
            className="mt-2 self-start"
          />
        ) : unlisted ? null : (
          <p className="text-secondary-foreground mt-1 flex min-w-0 items-baseline gap-1.5 text-[0.8125rem]">
            {next && nextHeading ? (
              <>
                <span className="shrink-0">{t("web.tv.onNow.upNext")}</span>
                <span className="shrink-0 tabular-nums">
                  {formatTime(next.program.start_at, { timeZone })}
                </span>
                <span dir="auto" className="text-foreground truncate font-semibold">
                  {nextHeading}
                </span>
              </>
            ) : (
              <span className="truncate">{t("web.tv.onNow.nothingNext")}</span>
            )}
          </p>
        )}
      </div>
    </article>
  );
});
