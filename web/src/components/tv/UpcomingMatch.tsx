import { CalendarClock } from "lucide-react";
import { Link, useLocation, useSearchParams } from "react-router";
import type { TVChannel } from "@/api/v2/tv";
import { useTVProfileId } from "@/hooks/queries/tv";
import { useT } from "@/i18n";
import { guideTargetParams, type ProgramMatch } from "@/lib/tv/upcomingMatch";
import { cn } from "@/lib/utils";
import { upcomingTime } from "./programText";
import { useDockedChannelId } from "./useDockedChannelId";

/** Why a search lists a channel whose program now does not say it: the later one it found, and the way to it. */
export function UpcomingMatch({
  channel,
  match,
  nowMs,
  timeZone,
  className,
}: {
  channel: TVChannel;
  match: ProgramMatch;
  nowMs: number;
  timeZone: string;
  className?: string;
}) {
  const t = useT();
  const [params] = useSearchParams();
  const { state } = useLocation();
  const profile = useTVProfileId();
  const docked = useDockedChannelId() !== undefined;
  const values = { title: match.title, time: upcomingTime(t, match.startMs, nowMs, timeZone) };
  const target = guideTargetParams(params, { channelId: channel.id, atMs: match.startMs });
  return (
    <Link
      to={{ search: target.toString() }}
      replace={docked}
      // The filters it takes along are this profile's (`WatchEntryState`).
      state={{ ...(docked ? state : undefined), profile }}
      aria-label={t("web.tv.search.showInGuide", values)}
      data-testid="upcoming-match"
      className={cn(
        "bg-secondary text-secondary-foreground hover:bg-accent focus-visible:ring-ring flex min-w-0 items-start gap-2 rounded-lg px-2.5 py-2 text-[0.8125rem] leading-snug font-semibold outline-none focus-visible:ring-2",
        className,
      )}
    >
      <CalendarClock aria-hidden="true" className="mt-px size-4 shrink-0" />
      <span dir="auto" className="line-clamp-2 min-w-0">
        {t("tv.search.upcoming", values)}
      </span>
    </Link>
  );
}
