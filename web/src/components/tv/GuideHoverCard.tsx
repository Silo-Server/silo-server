import {
  useEffect,
  useId,
  useImperativeHandle,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
  type Ref,
} from "react";
import type { TVChannel } from "@/api/v2/tv";
import { Popover, PopoverAnchor, PopoverContent } from "@/components/ui/popover";
import { useTVPlaying } from "@/hooks/useTVPlaying";
import { guideCellKind, type GuideRow } from "@/lib/tv/guide";
import type { GuideHover } from "./GuideRow";
import { panelOfCell, playingInBlock } from "./panelData";
import { ProgramPanel } from "./ProgramPanel";

/** How long the mouse rests on a cell's info mark before its card opens: it was gone to on purpose. */
export const HOVER_OPEN_MS = 120;
/**
 * How long an open card stays when the mouse leaves its cell, for another
 * cell or for none: time to reach the card, whose buttons can be pressed.
 */
export const HOVER_LEAVE_MS = 250;
/** How long after the guide has moved under a resting mouse its card opens again. */
export const HOVER_SETTLE_MS = 800;
/** A cell that moved less than this, in pixels, is where it was. */
const MOVED_PX = 2;

export interface GuideHoverHandle {
  over: (hover: GuideHover | null) => void;
}

interface GuideHoverCardProps {
  ref: Ref<GuideHoverHandle>;
  /** A channel's row as it is now: a favorite set in the card shows in it. */
  rowOf: (channelId: string) => GuideRow | undefined;
  nowMs: number;
  timeZone: string;
  onToggleFavorite: (channel: TVChannel) => void;
}

/**
 * The details of the program whose info mark a mouse is on, in a card beside its cell. It
 * is for a mouse only and takes no focus: the keyboard and touch have the
 * same details in the panel or the sheet. Pressing or typing puts it away. So
 * does moving the guide, until it rests again; a scroll of anything else, or
 * of nothing, does not.
 */
export function GuideHoverCard({ ref, rowOf, ...details }: GuideHoverCardProps) {
  const [open, setOpen] = useState<GuideHover | null>(null);
  const openRef = useRef<GuideHover | null>(null);
  // The cell the mouse is on, as it last moved.
  const overRef = useRef<GuideHover | null>(null);
  // A cell that was pressed: no card for it until the mouse has left it.
  const pressedRef = useRef<string | null>(null);
  // Where that cell was: a scroll that leaves it there moved something else.
  const placeRef = useRef<{ left: number; top: number } | null>(null);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const contentRef = useRef<HTMLDivElement>(null);

  const actions = useMemo(() => {
    const show = (hover: GuideHover | null) => {
      clearTimeout(timer.current);
      timer.current = undefined;
      openRef.current = hover;
      setOpen(hover);
    };
    const later = (ms: number) => {
      clearTimeout(timer.current);
      timer.current = setTimeout(() => show(overRef.current), ms);
    };
    /** Whether the mouse's cell has moved on the screen since it was last looked at. */
    const moved = () => {
      const element = (openRef.current ?? overRef.current)?.element;
      if (!element) return false;
      const { left, top } = element.getBoundingClientRect();
      const was = placeRef.current;
      placeRef.current = { left, top };
      return !was || Math.abs(was.left - left) > MOVED_PX || Math.abs(was.top - top) > MOVED_PX;
    };
    return {
      show,
      scrolled: () => {
        if (!moved()) return;
        if (openRef.current) show(null);
        // The browser says when another cell comes under the mouse; this is for the same one.
        if (overRef.current && overRef.current.cell.key !== pressedRef.current)
          later(HOVER_SETTLE_MS);
      },
      /** The mouse is in the card: it stays. */
      hold: () => {
        clearTimeout(timer.current);
        timer.current = undefined;
      },
      leave: () => {
        overRef.current = null;
        later(HOVER_LEAVE_MS);
      },
      over: (hover: GuideHover | null) => {
        const before = overRef.current?.cell.key;
        overRef.current = hover;
        const key = hover?.cell.key;
        if (hover && (key !== before || !placeRef.current)) {
          const { left, top } = hover.element.getBoundingClientRect();
          placeRef.current = { left, top };
        }
        if (key !== pressedRef.current) pressedRef.current = null;
        if (!hover) {
          if (openRef.current) later(HOVER_LEAVE_MS);
          else clearTimeout(timer.current);
          return;
        }
        if (key === pressedRef.current) return;
        if (key === openRef.current?.cell.key) {
          // Back on the cell whose card is open.
          clearTimeout(timer.current);
          timer.current = undefined;
        } else if (key !== before || timer.current === undefined) {
          later(openRef.current ? HOVER_LEAVE_MS : HOVER_OPEN_MS);
        }
      },
    };
  }, []);
  useImperativeHandle(ref, () => ({ over: actions.over }), [actions]);

  useEffect(() => {
    const away = (event: Event) => {
      // The card's own scrolling and buttons are not the guide's.
      if (event.target instanceof Node && contentRef.current?.contains(event.target)) return;
      // The window's own blur only: pressing a button in the card blurs what had focus before.
      if (event.type === "blur" && event.target !== window) return;
      if (event.type === "scroll") return actions.scrolled();
      // Pressing the mark itself asks for the card.
      if (event.target instanceof Element && event.target.closest("[data-guide-info]")) return;
      if (event.type === "pointerdown") pressedRef.current = overRef.current?.cell.key ?? null;
      if (openRef.current || timer.current !== undefined) actions.show(null);
    };
    const listeners = new AbortController();
    const options = { capture: true, passive: true, signal: listeners.signal };
    for (const type of ["scroll", "pointerdown", "keydown", "blur"])
      window.addEventListener(type, away, options);
    return () => {
      listeners.abort();
      clearTimeout(timer.current);
    };
  }, [actions]);

  // At the mouse across, for a cell can be wider than the screen; at the cell's edges up and down.
  const anchor = useMemo(
    () => ({
      current: {
        getBoundingClientRect: () => {
          const cell = open?.element.getBoundingClientRect();
          return new DOMRect(open?.x ?? 0, cell?.top ?? 0, 0, cell?.height ?? 0);
        },
      },
    }),
    [open],
  );
  if (!open) return null;
  return (
    <Popover open>
      <PopoverAnchor virtualRef={anchor} />
      <HoverCardContent
        key={open.cell.key}
        hover={open}
        rowOf={rowOf}
        contentRef={contentRef}
        onPointerEnter={actions.hold}
        onPointerLeave={actions.leave}
        {...details}
      />
    </Popover>
  );
}

function HoverCardContent({
  hover,
  rowOf,
  contentRef,
  onPointerEnter,
  onPointerLeave,
  nowMs,
  ...details
}: Omit<GuideHoverCardProps, "ref"> & {
  hover: GuideHover;
  contentRef: Ref<HTMLDivElement>;
  onPointerEnter: (event: ReactPointerEvent) => void;
  onPointerLeave: (event: ReactPointerEvent) => void;
}) {
  const headingId = useId();
  // As the guide has it now, or as it was when the mouse came to it.
  const row = rowOf(hover.row.channel.id) ?? hover.row;
  const cell = row.cells.find((candidate) => candidate.key === hover.cell.key) ?? hover.cell;
  // A block names no program: what plays in one on air is asked of On Now, as the panel does.
  const blockOnAir =
    guideCellKind(cell.cell) === "block" && cell.startMs <= nowMs && nowMs < cell.endMs;
  const playing = useTVPlaying(row.channel.id, { enabled: blockOnAir });
  const playingNow = blockOnAir ? playingInBlock(cell, playing.now, nowMs) : undefined;
  const panel = panelOfCell(row, cell, hover.summaries, nowMs);
  return (
    <PopoverContent
      ref={contentRef}
      side="top"
      align="center"
      sideOffset={6}
      collisionPadding={12}
      aria-labelledby={headingId}
      data-testid="guide-hover-card"
      // The remote's arrows stay in the guide: this is not a place to go to.
      data-nav-scope={undefined}
      className="w-[30rem] max-w-[calc(100vw-1.5rem)] rounded-2xl shadow-xl"
      onOpenAutoFocus={(event) => event.preventDefault()}
      onCloseAutoFocus={(event) => event.preventDefault()}
      onPointerEnter={onPointerEnter}
      onPointerLeave={onPointerLeave}
    >
      <ProgramPanel
        layout="card"
        panel={
          playingNow
            ? { ...panel, playing: { program: playingNow.program, summary: playingNow.summary } }
            : panel
        }
        nowMs={nowMs}
        headingId={headingId}
        {...details}
      />
    </PopoverContent>
  );
}
