import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { channelName } from "@/components/tv/channelName";
import { upcomingTime } from "@/components/tv/programText";
import type { TVChannel } from "@/api/v2/tv";
import { useAppLanguage, useT } from "@/i18n";
import type { ProgramMatch } from "@/lib/tv/upcomingMatch";

/** A program a search found that the rows listed do not name by themselves. */
export interface GuideMatch extends ProgramMatch {
  channel: TVChannel;
}

// How many are listed above the grid; the rest are found by their rows.
const MATCHES_SHOWN = 12;

/**
 * What a search found further on in the schedule, or inside a run of short
 * programs, above the grid: each says which channel has it and when, and
 * takes the grid there.
 */
export function GuideMatches({
  matches,
  nowMs,
  timeZone,
  onPick,
}: {
  matches: readonly GuideMatch[];
  nowMs: number;
  timeZone: string;
  onPick: (match: GuideMatch) => void;
}) {
  const t = useT();
  // Times come from a plain helper; follow language and clock-format changes.
  useAppLanguage();
  if (matches.length === 0) return null;
  return (
    <ul
      aria-label={t("web.tv.search.clipsLabel")}
      className="flex min-w-0 shrink-0 list-none gap-1.5 overflow-x-auto overscroll-x-contain"
    >
      {matches.slice(0, MATCHES_SHOWN).map((match) => (
        <li key={match.channel.id} className="max-w-full min-w-0 shrink-0">
          <button
            type="button"
            className="tv-touch bg-surface hover:bg-surface-hover focus-visible:ring-ring flex max-w-full min-w-0 items-center gap-1.5 rounded-full py-1 ps-1.5 pe-3 text-start text-xs outline-none focus-visible:ring-2 focus-visible:ring-inset"
            onClick={() => onPick(match)}
          >
            <ChannelBadge
              channel={match.channel}
              size="sm"
              className="size-6 rounded-full text-[0.5625rem]"
            />
            <span dir="auto" className="min-w-0 truncate font-semibold">
              {match.title}
            </span>
            <span dir="auto" className="text-muted-foreground max-w-[34%] shrink-0 truncate">
              {channelName(match.channel)}
            </span>
            <span className="text-muted-foreground shrink-0 tabular-nums">
              {upcomingTime(t, match.startMs, nowMs, timeZone)}
            </span>
          </button>
        </li>
      ))}
    </ul>
  );
}
