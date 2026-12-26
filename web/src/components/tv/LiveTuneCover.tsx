import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import "@/styles/player-hud.css";
import type { TVChannel, TVProgram } from "@/api/v2/tv";
import { useAppLanguage, useT } from "@/i18n";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { recentFrame } from "@/lib/tv/lastFrame";
import { titleWithYear } from "@/lib/tv/onNow";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { ChannelNumber } from "./ChannelNumber";
import { programTimes } from "./programText";

/** A wait shorter than this shows no progress at all: most tunes of a running channel are. */
const PROGRESS_DELAY_MS = 300;
/** A cover that follows another this soon continues its wait rather than starting one. */
const SAME_WAIT_MS = 250;

// One wait can pass through several covers (tuning, connecting, loading):
// it is one wait to the viewer, so the delay counts from its start. Only a
// busy cover is part of a wait; a refusal ends it, and a try after it is a
// new one.
const wait = { busy: 0, sinceMs: 0, endedMs: -Infinity };
function waitStart(now: number): number {
  if (wait.busy > 0 || now - wait.endedMs < SAME_WAIT_MS) return wait.sinceMs;
  wait.sinceMs = now;
  return now;
}

/**
 * The progress line of a busy cover. It is drawn only while the cover is
 * busy, so its wait begins when it mounts and ends when it goes; it shows
 * once the wait it belongs to has lasted `PROGRESS_DELAY_MS`. Its room is
 * kept while it waits to appear, so nothing moves when it does.
 */
function CoverProgress() {
  // Read as it first renders, so a cover that takes over from another in
  // the same moment continues that one's wait.
  const [sinceMs] = useState(() => waitStart(performance.now()));
  const [shown, setShown] = useState(() => performance.now() - sinceMs >= PROGRESS_DELAY_MS);
  useEffect(() => {
    wait.busy += 1;
    return () => {
      wait.busy -= 1;
      wait.endedMs = performance.now();
    };
  }, []);
  useEffect(() => {
    if (shown) return;
    const timer = setTimeout(
      () => setShown(true),
      Math.max(0, PROGRESS_DELAY_MS - (performance.now() - sinceMs)),
    );
    return () => clearTimeout(timer);
  }, [shown, sinceMs]);
  return (
    <span aria-hidden="true" className="hud-cover-progress-slot">
      {shown ? (
        <span data-testid="live-cover-progress" className="hud-cover-progress">
          <span />
        </span>
      ) : null}
    </span>
  );
}

/**
 * The picture the last channel left, dimmed, over the channel's own ground.
 * It is read as the cover is put in place, after the player that goes has
 * left its last picture and before anything is painted, so a zap never
 * shows black. With no recent picture the ground shows.
 */
function LastFrame() {
  const ref = useRef<HTMLCanvasElement>(null);
  useLayoutEffect(() => {
    const canvas = ref.current;
    const frame = recentFrame();
    if (!canvas || !frame) return;
    canvas.width = frame.width;
    canvas.height = frame.height;
    canvas.getContext("2d")?.drawImage(frame, 0, 0);
    canvas.hidden = false;
  }, []);
  return (
    <>
      <div aria-hidden="true" className="hud-cover-ground absolute inset-0" />
      <canvas
        ref={ref}
        hidden
        aria-hidden="true"
        data-testid="live-cover-frame"
        className="hud-cover-frame absolute inset-0 size-full object-cover"
      />
    </>
  );
}

interface LiveTuneCoverProps {
  channel?: Pick<TVChannel, "name" | "number" | "color" | "logo_url">;
  /** What the guide says the channel shows. */
  program?: Pick<TVProgram, "title" | "start_at" | "end_at">;
  year?: number;
  timeZone: string;
  zoneLabel?: string;
  /**
   * What is being waited for, as the server or the player reports it. With
   * it the cover is busy: a calm progress line appears once the wait has
   * lasted a moment. Without it nothing moves.
   */
  status?: ReactNode;
  /** A refusal or an end: what happened, and what can be done. */
  title?: string;
  detail?: ReactNode;
  actions?: ReactNode;
  /** The ways out, in the same places as on the player's own bar. */
  controls?: ReactNode;
  /** Laid over the player (absolute) or over the page (fixed). */
  placement?: "page" | "player";
}

/**
 * What a live channel shows from the press to its first frame, and when it
 * cannot play: the channel, by its logo, number and name, what the guide
 * says is on, and one line of what is happening. The last channel's picture
 * stays behind it, dimmed, through a zap; a first tune has the channel's
 * own color. Progress shows only for a wait that lasts, and never as a
 * percentage: no one knows how long a source takes to answer.
 */
export function LiveTuneCover({
  channel,
  program,
  year,
  timeZone,
  zoneLabel,
  status,
  title,
  detail,
  actions,
  controls,
  placement = "page",
}: LiveTuneCoverProps) {
  const t = useT();
  useAppLanguage();
  const busy = status !== undefined && status !== null;
  const color = channel ? knownChannelColor(channel.color) : undefined;
  const times = program ? programTimes(program, timeZone) : null;

  return (
    <div
      data-testid="live-cover"
      data-channel-color={color}
      className={cn(
        "hud z-50 overflow-hidden bg-black",
        placement === "page" ? "fixed inset-0" : "absolute inset-0",
      )}
    >
      <LastFrame />
      <div className="relative flex size-full flex-col items-center justify-center gap-6 px-6 pt-20 pb-12 text-center [@media(max-height:500px)]:gap-3 [@media(max-height:500px)]:pb-5">
        {channel ? (
          <div className="flex max-w-full min-w-0 flex-col items-center gap-4">
            <ChannelBadge
              channel={channel}
              size="xl"
              className={cn(
                "size-20 rounded-2xl text-2xl shadow-[0_1rem_2.5rem_-1rem_rgb(0_0_0/0.8)] sm:size-24 sm:rounded-3xl sm:text-3xl",
                // On a phone held sideways its room is the message's, and the button's under it.
                title && "[@media(max-height:500px)]:hidden",
              )}
            />
            <p className="flex max-w-full min-w-0 items-baseline justify-center gap-2.5">
              <ChannelNumber
                number={channel.number}
                className="min-w-0 text-xl font-semibold text-[var(--hud-ash)] sm:text-2xl"
              />
              <span
                dir="auto"
                className="min-w-0 truncate text-xl font-semibold tracking-tight sm:text-2xl"
              >
                {channel.name}
              </span>
            </p>
            {program && times ? (
              <p className="flex max-w-full min-w-0 flex-col items-center gap-0.5 text-sm sm:text-base">
                <span dir="auto" className="max-w-full truncate text-[var(--hud-paper)]">
                  {titleWithYear(program.title, year)}
                </span>
                <span className="text-[0.8125rem] text-[var(--hud-ash)] tabular-nums">
                  {t("web.tv.cell.timeRange", times)}
                  {zoneLabel ? <span> {zoneLabel}</span> : null}
                </span>
              </p>
            ) : null}
          </div>
        ) : null}

        <div className="flex max-w-md flex-col items-center gap-3">
          {/* Outside the status, which it would only make read again. */}
          {busy ? <CoverProgress /> : null}
          {/* What happened, or what is being waited for, read out as it changes. */}
          <div role="status" className="flex min-h-5 flex-col items-center gap-2">
            {title ? <h2 className="text-lg font-semibold">{title}</h2> : null}
            {detail ? (
              <p className="text-sm leading-relaxed text-[var(--hud-ash)]">{detail}</p>
            ) : null}
            {busy ? <p className="text-sm text-[var(--hud-ash)]">{status}</p> : null}
          </div>
        </div>

        {actions ? (
          <div className="flex flex-wrap items-center justify-center gap-2">{actions}</div>
        ) : null}
      </div>
      {controls}
    </div>
  );
}
