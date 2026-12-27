import { prefersReducedMotion } from "@/hooks/usePrefersReducedMotion";

/** Leave a little room for hand movement when clicking a program. */
const DRAG_THRESHOLD = 5;
const SAMPLE_MS = 80;
const FLICK_SPEED = 1; // CSS pixels per millisecond
const MAX_GLIDE_SPEED = 6;
const MAX_GLIDE_MS = 480;

function recordMove(samples: PointerEvent[], move: PointerEvent) {
  while (samples[0] && move.timeStamp - samples[0].timeStamp > SAMPLE_MS) samples.shift();
  const first = samples[0];
  const last = samples.at(-1);
  // When the pointer doubles back, measure from the turn.
  if (first && last && first !== last) {
    const dx = last.clientX - first.clientX;
    const dy = last.clientY - first.clientY;
    if (dx * (move.clientX - last.clientX) + dy * (move.clientY - last.clientY) < 0)
      samples.splice(0, samples.length - 1);
  }
  samples.push(move);
}

/** Carry only the last part of a pull, so a pause before release parks the guide. */
function glide(grid: HTMLElement, samples: PointerEvent[], releasedAt: number, done: () => void) {
  const first = samples[0];
  const last = samples.at(-1);
  if (!first || !last || first === last) return;
  const dx = first.clientX - last.clientX;
  const dy = first.clientY - last.clientY;
  const distance = Math.hypot(dx, dy);
  // Give a single short movement at least two frames at 60 Hz so a few
  // pixels of hand movement cannot produce a high release speed.
  const elapsed = Math.max(32, releasedAt - first.timeStamp);
  const speed = distance / elapsed;
  if (releasedAt - last.timeStamp >= SAMPLE_MS || speed < 0.15 || prefersReducedMotion()) return;

  // Keep gentle pulls at release speed. Boost only the part above the
  // flick threshold, using the same scale on both axes to preserve direction.
  const boost = Math.max(0, speed - FLICK_SPEED) * 0.5;
  const launchSpeed = Math.min(MAX_GLIDE_SPEED, speed + boost);
  const duration = Math.min(MAX_GLIDE_MS, 240 + 60 * launchSpeed);
  // A cubic ease out starts at three times its average speed.
  const scale = (launchSpeed * duration) / (3 * distance);
  const { scrollLeft, scrollTop } = grid;
  const start = performance.now();
  const listeners = new AbortController();
  let frame: number;
  const stop = () => {
    listeners.abort();
    cancelAnimationFrame(frame);
    done();
  };
  const tick = (now: number) => {
    const t = Math.min(1, Math.max(0, now - start) / duration);
    const offset = scale * (1 - (1 - t) ** 3);
    grid.scrollLeft = scrollLeft + dx * offset;
    grid.scrollTop = scrollTop + dy * offset;
    if (t < 1) frame = requestAnimationFrame(tick);
    else stop();
  };

  // Also stop for actions outside the grid, such as jumping back to Now.
  const options = { capture: true, passive: true, signal: listeners.signal };
  window.addEventListener("pointerdown", stop, options);
  window.addEventListener("wheel", stop, options);
  window.addEventListener("keydown", stop, options);
  window.addEventListener("blur", stop, { signal: listeners.signal });
  frame = requestAnimationFrame(tick);
  return stop;
}

function onScrollbar(grid: HTMLElement, event: PointerEvent) {
  if (event.target !== grid) return false;
  const rect = grid.getBoundingClientRect();
  return (
    (grid.offsetWidth > grid.clientWidth && event.clientX - rect.left >= grid.clientWidth) ||
    (grid.offsetHeight > grid.clientHeight && event.clientY - rect.top >= grid.clientHeight)
  );
}

/**
 * Pan the scroll container itself, so the virtual rows, ruler and sticky
 * channel column all follow the same viewport. Touch keeps native momentum.
 */
export function bindGuidePan(
  grid: HTMLElement,
  onManualScroll: () => void,
  onDrag: (dragging: boolean) => void,
) {
  let finish: (() => void) | undefined;
  let dragged = false;

  const down = (event: PointerEvent) => {
    onManualScroll();
    if (event.button !== 0) return;
    finish?.();
    dragged = false;

    // Forced colors can expose native scrollbars. Let the browser move
    // their thumbs while keeping the guide's deferred reads in sync.
    const native = onScrollbar(grid, event);
    if (!native && event.pointerType !== "mouse") return;
    const { pointerId, clientX, clientY } = event;
    const { scrollLeft, scrollTop } = grid;
    const listeners = new AbortController();
    const options = { capture: true, signal: listeners.signal };

    const samples = [event];
    const settled = () => {
      finish = undefined;
      onDrag(false);
    };
    const end = (reason?: Event) => {
      listeners.abort();
      finish = undefined;
      if (grid.hasPointerCapture?.(pointerId)) grid.releasePointerCapture(pointerId);
      grid.removeAttribute("data-panning");
      if (dragged && reason?.type === "pointerup") {
        finish = glide(grid, samples, reason.timeStamp, settled);
      }
      if (!finish && (dragged || native)) settled();
    };
    finish = end;
    const release = (up: PointerEvent) => {
      if (up.pointerId === pointerId) end(up);
    };
    window.addEventListener("pointerup", release, options);
    window.addEventListener("pointercancel", release, options);
    // A cell can take focus when pressed. Only leaving the window ends the gesture.
    window.addEventListener("blur", end, { signal: listeners.signal });
    if (native) {
      window.addEventListener("mouseup", end, options);
      onDrag(true);
      return;
    }

    grid.addEventListener("lostpointercapture", release, options);
    window.addEventListener(
      "pointermove",
      (move) => {
        if (move.pointerId !== pointerId) return;
        if (!(move.buttons & 1)) return end();
        const dx = clientX - move.clientX;
        const dy = clientY - move.clientY;
        if (!dragged) {
          if (Math.hypot(dx, dy) < DRAG_THRESHOLD) return;
          // Wait until this is a drag before capturing, so ordinary clicks
          // still reach the program, station or favorite under the pointer.
          grid.setPointerCapture?.(pointerId);
          grid.setAttribute("data-panning", "");
          dragged = true;
          onDrag(true);
        }
        recordMove(samples, move);
        grid.scrollLeft = scrollLeft + dx;
        grid.scrollTop = scrollTop + dy;
      },
      options,
    );
  };

  const blockDragClick = (event: MouseEvent) => {
    if (!dragged || event.detail === 0) return;
    event.preventDefault();
    event.stopPropagation();
  };

  grid.addEventListener("wheel", onManualScroll, { passive: true });
  grid.addEventListener("pointerdown", down, { passive: true });
  grid.addEventListener("click", blockDragClick, true);
  grid.addEventListener("dblclick", blockDragClick, true);
  return () => {
    finish?.();
    grid.removeEventListener("wheel", onManualScroll);
    grid.removeEventListener("pointerdown", down);
    grid.removeEventListener("click", blockDragClick, true);
    grid.removeEventListener("dblclick", blockDragClick, true);
  };
}
