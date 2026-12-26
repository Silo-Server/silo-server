import { useId } from "react";
import { Link } from "react-router";
import { Play } from "lucide-react";
import type { TVOnNowItem } from "@/api/v2/tv";
import { ClampedText } from "@/components/ClampedText";
import { Button } from "@/components/ui/button";
import { useClampCut } from "@/hooks/useClampCut";
import { useAppLanguage, useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { channelName, watchHref } from "./channelName";
import { useWatchEntry } from "./watchEntry";
import { describeOnNow } from "./onNowText";
import { ProgramArtwork } from "./ProgramArtwork";
import { ProgramBadge } from "./ProgramBadge";
import { ProgramProgress } from "./ProgramProgress";
import { overviewText, programTimes } from "./programText";
import { TimeLeft } from "./TimeLeft";

interface ContinueWatchingProps {
  /** The channel this device watched last, with what it shows now. */
  item: TVOnNowItem;
  nowMs: number;
  timeZone: string;
  onDetails: (item: TVOnNowItem) => void;
}

/**
 * The way back to the channel this device watched last, above the lineup:
 * what it shows now, over that program's picture. Its Resume is the page's
 * one filled button.
 */
export function ContinueWatching({ item, nowMs, timeZone, onDetails }: ContinueWatchingProps) {
  const watchEntry = useWatchEntry();
  const t = useT();
  useAppLanguage();
  const headingId = useId();
  const { channel } = item;
  const name = channelName(channel);
  const { program, summary, unlisted, heading, secondLine, endMs, ended, progress, nextHeading } =
    describeOnNow(t, item, nowMs);
  const overview = overviewText(summary?.overview);
  const titleRef = useClampCut<HTMLHeadingElement>(heading);

  return (
    <section
      aria-labelledby={headingId}
      data-channel-color={knownChannelColor(channel.color)}
      className="bg-card relative isolate overflow-hidden rounded-2xl"
    >
      {program ? (
        <div aria-hidden="true" className="absolute inset-y-0 end-0 -z-10 w-full sm:w-[62%]">
          <ProgramArtwork
            summary={summary}
            channel={channel}
            image={program.image_url}
            sizes="(min-width: 640px) 62vw, 100vw"
            className="size-full"
          />
          {/* The picture dissolves into the panel on the reading side and at the foot. */}
          <div className="from-card via-card/80 absolute inset-0 bg-gradient-to-r to-[color-mix(in_srgb,var(--card)_35%,transparent)] max-sm:via-[color-mix(in_srgb,var(--card)_82%,transparent)] max-sm:to-[color-mix(in_srgb,var(--card)_70%,transparent)] rtl:bg-gradient-to-l" />
          <div className="from-card/85 absolute inset-0 bg-gradient-to-t to-transparent" />
        </div>
      ) : null}
      <div className="flex flex-col gap-4 p-4 sm:p-6 lg:flex-row lg:items-end lg:gap-8">
        <div className="flex min-w-0 flex-1 flex-col gap-2 lg:max-w-2xl">
          <p className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5 text-sm">
            <span className="bg-secondary text-secondary-foreground rounded-full px-2.5 py-1 text-[0.6875rem] leading-none font-bold tracking-wide uppercase">
              {t("web.tv.continue.label")}
            </span>
            <ChannelBadge channel={channel} size="sm" className="size-6 text-[0.5625rem]" />
            <span dir="auto" className="text-foreground min-w-0 truncate font-semibold">
              {name}
            </span>
            {program ? (
              <span className="tabular-nums">
                {t("web.tv.cell.timeRange", programTimes(program, timeZone))}
              </span>
            ) : null}
          </p>
          <div className="min-w-0">
            <h2
              ref={titleRef}
              dir="auto"
              className={cn(
                "bidi-text line-clamp-2 text-xl leading-tight font-extrabold tracking-tight sm:text-2xl",
                unlisted && "text-muted-foreground text-lg font-semibold sm:text-xl",
              )}
            >
              <span id={headingId}>{heading}</span>
              {program ? (
                <ProgramBadge
                  program={program}
                  onNow={!ended}
                  overPicture
                  className="ms-2 align-middle"
                />
              ) : null}
            </h2>
            {secondLine ? (
              <p dir="auto" className="text-muted-foreground mt-0.5 truncate text-sm font-medium">
                {secondLine}
              </p>
            ) : null}
          </div>
          {/* Nothing the profile may play is on: what follows is still worth saying. */}
          {!program && item.next && nextHeading ? (
            <p className="text-muted-foreground flex min-w-0 items-baseline gap-1.5 text-sm">
              <span className="shrink-0">{t("web.tv.onNow.upNext")}</span>
              <span className="shrink-0 tabular-nums">
                {formatTime(item.next.program.start_at, { timeZone })}
              </span>
              <span dir="auto" className="text-foreground min-w-0 truncate font-semibold">
                {nextHeading}
              </span>
            </p>
          ) : null}
          {overview ? (
            <ClampedText
              text={overview}
              className="text-secondary-foreground line-clamp-2 max-w-xl text-sm leading-relaxed"
            />
          ) : null}
          {program && !ended ? (
            <div className="flex max-w-sm items-center gap-3 pt-1">
              <ProgramProgress
                title={heading}
                value={progress}
                endMs={endMs}
                nowMs={nowMs}
                className="bg-muted-foreground/30 flex-1"
                fillClassName="bg-[var(--channel-accent,var(--primary))]"
              />
              <TimeLeft
                endMs={endMs}
                nowMs={nowMs}
                className="text-muted-foreground shrink-0 text-xs font-medium tabular-nums"
              />
            </div>
          ) : null}
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button asChild className="min-w-0 flex-1 rounded-full sm:flex-none">
            <Link
              to={watchHref(channel)}
              {...watchEntry}
              aria-label={t("web.tv.lastTuned.resume", { channel: name })}
            >
              <Play className="fill-current" aria-hidden="true" />
              {t("web.tv.continue.resume")}
            </Link>
          </Button>
          {program ? (
            <Button
              type="button"
              variant="secondary"
              className="flex-1 rounded-full sm:flex-none"
              aria-label={t("web.tv.onNow.detailsOf", { title: heading })}
              onClick={() => onDetails(item)}
            >
              {t("web.tv.onNow.details")}
            </Button>
          ) : null}
        </div>
      </div>
    </section>
  );
}
