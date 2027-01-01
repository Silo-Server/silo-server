import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";

import { prefersReducedMotion } from "@/hooks/usePrefersReducedMotion";

import { Notice } from "./Notice";

/** How long the placeholder rows take to fade out; `hud-wait-leaving` in player-hud.css. */
const LEAVING_MS = 200;
/** By when the last row has arrived; `hud-arrive` in player-hud.css. */
const ARRIVING_MS = 800;
const GROW_MS = 320;
const GROW: KeyframeAnimationOptions = {
  duration: GROW_MS,
  easing: "cubic-bezier(0.22, 1, 0.36, 1)",
};

/** The widths of each placeholder row's bars, uneven as sentences are. */
const ROWS = [
  ["w-full", "w-3/5"],
  ["w-11/12", "w-4/5"],
  ["w-full", "w-2/5"],
] as const;

function Placeholders({ rows, timed }: { rows: number; timed: boolean }) {
  return (
    <div aria-hidden="true">
      {ROWS.slice(0, rows).map((bars, row) => (
        <div key={row} className="hud-item hud-wait-row pointer-events-none">
          <span className="flex min-w-0 flex-1 flex-col gap-2">
            {bars.map((width) => (
              <span key={width} className={`hud-wait-bar ${width}`} />
            ))}
          </span>
          {timed ? <span className="hud-wait-bar w-10 shrink-0" /> : null}
        </div>
      ))}
    </div>
  );
}

const standingRow = (box: HTMLElement) => box.querySelector<HTMLElement>("[data-standing]");

/** The height `box` comes to rest at: an arrival inside it may be easing its own. */
function restingHeight(box: HTMLElement): number {
  const easing = (box.getAnimations?.({ subtree: true }) ?? []).filter(
    (animation) => animation.id === "recap-height",
  );
  const times = easing.map((animation) => animation.currentTime);
  for (const animation of easing) animation.currentTime = GROW_MS;
  const height = box.offsetHeight;
  easing.forEach((animation, index) => (animation.currentTime = times[index] ?? 0));
  return height;
}

interface RecapArrivalProps {
  /** True while the recap is being read or written: its place is held by placeholder rows. */
  busy: boolean;
  /** What the wait is for. */
  label: string;
  /** Why there is no recap to show, once it is known. */
  notice?: string | null;
  /** How many placeholder rows hold the recap's place, 3 at most. */
  rows?: number;
  /** False where the recap's rows name no time. */
  timed?: boolean;
  /** Names what `children` shows. A new one, such as "So far" for a later point, arrives like the first. */
  version?: string | number;
  /**
   * The recap, under the placeholder rows while busy. Its list rows arrive one by one, and so does
   * a direct child marked `data-arrives`. A row marked `data-standing` was there before it, and glides.
   */
  children?: ReactNode;
}

/**
 * The wait for a recap and its arrival. The placeholder rows fade out where
 * the recap's rows fade in one after another, and the height eases from the one
 * to the other, so what stands below glides instead of jumping. A recap that
 * was ready when this mounted just shows. One status line holds the wait and
 * then the notice, so that a screen reader hears it change.
 */
export function RecapArrival({
  busy,
  label,
  notice = null,
  rows = ROWS.length,
  timed = true,
  version,
  children,
}: RecapArrivalProps) {
  const boxRef = useRef<HTMLDivElement>(null);
  /** What is on screen: the height, and where the standing row stands. */
  const seen = useRef({ height: 0, standing: 0 });
  const motions = useRef<Animation[]>([]);
  const [phase, setPhase] = useState<"still" | "leaving" | "arriving">("still");
  // `changes` counts the times what is shown was replaced.
  const [last, setLast] = useState({ busy, version, changes: 0 });
  if (last.busy !== busy || last.version !== version) {
    setLast({ busy, version, changes: last.changes + 1 });
    if (busy || notice !== null) setPhase("still");
    else setPhase(last.busy ? "leaving" : "arriving");
  }

  // A row opened inside changes the height without a render here, so it is observed. The observer
  // reports after the layout effect below, which therefore still finds what was there before.
  useLayoutEffect(() => {
    if (typeof ResizeObserver === "undefined") return;
    const box = boxRef.current!;
    const observer = new ResizeObserver(() => {
      seen.current = { height: box.offsetHeight, standing: standingRow(box)?.offsetTop ?? 0 };
    });
    observer.observe(box);
    return () => observer.disconnect();
  }, []);

  useLayoutEffect(() => {
    const box = boxRef.current!;
    const { height, standing } = seen.current;
    for (const motion of motions.current.splice(0)) motion.cancel();
    // An old TV's browser may lack the animation, and the recap shows without.
    if (last.changes === 0 || height === 0 || typeof box.animate !== "function") return;
    if (prefersReducedMotion()) return;
    const row = standingRow(box);
    if (row) {
      const moved = standing - row.offsetTop;
      motions.current.push(
        row.animate([{ transform: `translateY(${moved}px)` }, { transform: "none" }], GROW),
      );
    }
    motions.current.push(
      box.animate(
        [
          { height: `${height}px`, overflow: "clip" },
          { height: `${restingHeight(box)}px`, overflow: "clip" },
        ],
        { ...GROW, id: "recap-height" },
      ),
    );
  }, [last.changes]);

  useEffect(() => {
    if (phase === "still") return;
    const timer =
      phase === "leaving"
        ? window.setTimeout(() => setPhase("arriving"), LEAVING_MS)
        : window.setTimeout(() => setPhase("still"), ARRIVING_MS);
    return () => window.clearTimeout(timer);
  }, [phase]);

  const leaving = phase === "leaving";
  const waiting = busy || leaving;
  let wait = "";
  if (leaving) wait = "hud-wait hud-wait-leaving absolute inset-x-0 top-0";
  else if (busy) wait = "hud-wait";

  return (
    <div ref={boxRef} className="relative">
      {waiting || notice !== null ? (
        <div aria-hidden={leaving || undefined} className={wait}>
          <Notice busy={waiting}>{waiting ? label : notice}</Notice>
          {waiting ? <Placeholders rows={rows} timed={timed} /> : null}
        </div>
      ) : null}
      <div className={phase === "still" ? undefined : "hud-arrive"}>{children}</div>
    </div>
  );
}
