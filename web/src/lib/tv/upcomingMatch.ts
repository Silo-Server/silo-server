import type { TVChannel } from "@/api/v2/tv";

/** A program a search found on a channel, with its times. */
export interface ProgramMatch {
  title: string;
  startMs: number;
  endMs: number;
}

/** The program `channel` was found by, on now or later; undefined for one found by its own name or number. */
export function programMatch(channel: TVChannel): ProgramMatch | undefined {
  const match = channel.matched;
  if (!match?.program_title || !match.program_start_at || !match.program_end_at) return undefined;
  return {
    title: match.program_title,
    startMs: Date.parse(match.program_start_at),
    endMs: Date.parse(match.program_end_at),
  };
}

/** The program `channel` was found by, when it has not begun: what is on now does not say why it is listed. */
export function upcomingMatch(channel: TVChannel, nowMs: number): ProgramMatch | undefined {
  const match = channel.matched?.by === "upcoming" ? programMatch(channel) : undefined;
  return match && match.startMs > nowMs ? match : undefined;
}

/** A channel and a time the guide is opened at. */
export interface GuideTarget {
  channelId: string;
  atMs: number;
}

/**
 * The address, from `params`, of the guide at a channel and a time. It is the
 * whole list the page is narrowed to, not the search: the way back leads to that.
 */
export function guideTargetParams(
  params: URLSearchParams,
  { channelId, atMs }: GuideTarget,
): URLSearchParams {
  const next = new URLSearchParams(params);
  next.delete("q");
  next.set("view", "grid");
  next.set("channel", channelId);
  next.set("at", new Date(atMs).toISOString());
  return next;
}

export function readGuideTarget(
  channelId: string | null,
  at: string | null,
): GuideTarget | undefined {
  const atMs = Date.parse(at ?? "");
  return channelId && Number.isFinite(atMs) ? { channelId, atMs } : undefined;
}
