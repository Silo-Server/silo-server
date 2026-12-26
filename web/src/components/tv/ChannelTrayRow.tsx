import type { CSSProperties } from "react";
import { AudioLines, CalendarClock, Star } from "lucide-react";
import type { TVChannel, TVOnNowItem } from "@/api/v2/tv";
import { useT } from "@/i18n";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { isUnlisted } from "@/lib/tv/guide";
import { playingAt, programHeading, progressThrough } from "@/lib/tv/onNow";
import { useUnplayable } from "@/lib/tv/unplayable";
import { upcomingMatch } from "@/lib/tv/upcomingMatch";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { channelName, SEPARATOR } from "./channelName";
import { ChannelNumber } from "./ChannelNumber";
import { ProgramBadge } from "./ProgramBadge";
import { upcomingTime } from "./programText";
import { TimeLeft } from "./TimeLeft";
import { UnplayableMark } from "./UnplayableMark";

/** One channel of the player's list: its number, logo and name, what it shows now and how long is left. */
export function TrayRow({
  entry,
  nowMs,
  numberChars,
  current,
  tabStop,
  timeZone,
  onFocus,
  onPick,
}: {
  entry: TVOnNowItem;
  nowMs: number;
  numberChars: number;
  current: boolean;
  tabStop: boolean;
  onFocus: () => void;
  timeZone: string;
  onPick: (entry: TVOnNowItem) => void;
}) {
  const t = useT();
  const channel: TVChannel = entry.channel;
  // Between reads the row is stepped on by the clock: a program that has ended gives way to the next.
  const now = playingAt(entry, nowMs).now;
  const unlisted = isUnlisted(now?.program);
  const unplayable = useUnplayable(channel);
  // A later program the search found: when it is on, in place of what is on now.
  const match = upcomingMatch(channel, nowMs);
  const later = match && {
    title: match.title,
    time: upcomingTime(t, match.startMs, nowMs, timeZone),
  };
  const program = later || unlisted ? undefined : now?.program;
  const label =
    later && [channelName(channel), t("web.tv.search.showInGuide", later)].join(SEPARATOR);
  const endMs = program ? Date.parse(program.end_at) : 0;
  return (
    <button
      type="button"
      data-channel={channel.id}
      data-channel-color={knownChannelColor(channel.color)}
      data-autofocus={current ? "" : undefined}
      aria-current={current ? "true" : undefined}
      tabIndex={tabStop ? 0 : -1}
      onFocus={onFocus}
      // It opens the guide at that time: what the channel shows now is not what was looked for.
      aria-label={label}
      onClick={() => onPick(entry)}
      style={{ "--tray-number": `${numberChars}ch` } as CSSProperties}
      className={cn(
        "tv-tray-row relative grid size-full grid-cols-[var(--tray-number)_2.75rem_minmax(0,1fr)] items-center gap-3 rounded-xl px-3 text-start outline-none hover:bg-[var(--hud-hover)] focus-visible:ring-2 focus-visible:ring-[var(--hud-paper)] focus-visible:ring-inset",
        current && "bg-[var(--hud-hover)]",
      )}
    >
      {current ? (
        // The playing channel: a mark in the lamp, the color of where the viewer is.
        <span
          aria-hidden="true"
          className="absolute inset-y-3 start-0 w-1 rounded-full bg-[var(--hud-lamp)]"
        />
      ) : null}
      {/* The number's column, there whether or not this channel has one. */}
      <span className="min-w-0">
        <ChannelNumber
          number={channel.number}
          className={cn(
            "block min-w-0 truncate text-lg leading-none font-semibold",
            current ? "text-[var(--hud-paper)]" : "text-[var(--hud-ash)]",
          )}
        />
      </span>
      <ChannelBadge
        channel={channel}
        size="md"
        className={cn("size-11 rounded-lg text-[0.6875rem]", unplayable && "opacity-50 grayscale")}
      />
      <span className="flex min-w-0 flex-col gap-0.5">
        <span className="flex min-w-0 items-center gap-1.5 text-xs text-[var(--hud-ash)]">
          {current ? (
            <AudioLines aria-hidden="true" className="size-3.5 shrink-0 text-[var(--hud-lamp)]" />
          ) : null}
          <span dir="auto" className="truncate font-semibold">
            {channel.name}
          </span>
          {channel.favorite ? (
            <Star
              aria-hidden="true"
              className="text-warning-label size-3.5 shrink-0 fill-current"
            />
          ) : null}
          {/* The mark stands where the time left would: nobody can watch it. */}
          <UnplayableMark
            channel={channel}
            className="ms-auto border-white/30 text-[var(--hud-ash)]"
          />
          {nowMs < endMs && !unplayable ? (
            <TimeLeft endMs={endMs} nowMs={nowMs} className="ms-auto shrink-0 tabular-nums" />
          ) : null}
        </span>
        {program ? (
          <>
            <span className="flex min-w-0 items-center gap-1.5">
              <span
                dir="auto"
                className={cn(
                  "truncate text-sm font-semibold",
                  unplayable && "text-[var(--hud-ash)]",
                )}
              >
                {programHeading(program, now?.summary)}
              </span>
              <ProgramBadge program={program} onNow overPicture />
            </span>
            <span
              aria-hidden="true"
              className="mt-0.5 h-0.5 overflow-hidden rounded-full bg-white/15"
            >
              <span
                className="block h-full bg-[var(--channel-accent,var(--hud-lamp))]"
                style={{
                  width: `${100 * progressThrough(Date.parse(program.start_at), endMs, nowMs)}%`,
                }}
              />
            </span>
          </>
        ) : later ? (
          <span className="flex min-w-0 items-center gap-1.5 text-sm font-semibold">
            <CalendarClock aria-hidden="true" className="size-4 shrink-0" />
            <span dir="auto" className="truncate">
              {later.title}
            </span>
            <span className="shrink-0 text-[var(--hud-ash)] tabular-nums">{later.time}</span>
          </span>
        ) : (
          <span className="truncate text-sm text-[var(--hud-ash)]">
            {t(unlisted ? "tv.guide.noListings" : "web.tv.cell.unavailable")}
          </span>
        )}
      </span>
    </button>
  );
}
