// TODO: this file redefines document, which is not configurable in VM contexts,
// so it runs on the threads pool (THREADS_TESTS in vite.config.ts). Make it VM-
// safe and drop it from that list.

import { afterEach, describe, expect, it, vi } from "vitest";
import { initPointerCapability } from "./pointerCapability";

const ATTR = "data-fine-pointer";

/** A window stub whose matchMedia answer is ours to choose — jsdom has none. */
function windowWith(matches: boolean | undefined) {
  const listeners = new Set<(event: MediaQueryListEvent) => void>();
  const win = {
    matchMedia:
      matches === undefined
        ? undefined
        : () => ({
            matches,
            addEventListener: (_: string, fn: (event: MediaQueryListEvent) => void) =>
              listeners.add(fn),
            removeEventListener: (_: string, fn: (event: MediaQueryListEvent) => void) =>
              listeners.delete(fn),
          }),
  } as unknown as Window;
  return {
    win,
    emit: (value: boolean) =>
      listeners.forEach((fn) => fn({ matches: value } as MediaQueryListEvent)),
  };
}

function pointer(type: string, eventType = "pointermove", buttons = 0) {
  const event = new Event(eventType, { bubbles: true }) as PointerEvent;
  Object.defineProperty(event, "pointerType", { value: type });
  Object.defineProperty(event, "buttons", { value: buttons });
  return event;
}

const cleanups: Array<() => void> = [];
function start(matches: boolean | undefined) {
  const { win, emit } = windowWith(matches);
  const stop = initPointerCapability({ doc: document, win });
  cleanups.push(stop);
  return { stop, emit };
}

afterEach(() => {
  while (cleanups.length) cleanups.pop()?.();
  document.documentElement.removeAttribute(ATTR);
});

describe("initPointerCapability", () => {
  it("follows the last pointer used across a switch", () => {
    start(false);
    document.dispatchEvent(pointer("mouse"));
    expect(document.documentElement.getAttribute(ATTR)).toBe("true");
    document.dispatchEvent(pointer("touch", "pointerdown"));
    expect(document.documentElement.getAttribute(ATTR)).toBe("false");
    document.dispatchEvent(pointer("mouse"));
    expect(document.documentElement.getAttribute(ATTR)).toBe("true");
  });

  it("drops the click from a press that began on a hidden hover-only control", () => {
    // A hybrid last used with a mouse hides `.pointer-reveal` controls, which
    // still take hits. A touch there clears the flag and reveals the control
    // before the tap's click arrives, so the click would run an action the user
    // never saw.
    start(true);
    document.dispatchEvent(pointer("mouse"));
    const control = document.createElement("button");
    control.className = "pointer-reveal";
    control.style.opacity = "0";
    const activated = vi.fn();
    control.addEventListener("click", activated);
    document.body.append(control);
    try {
      control.dispatchEvent(pointer("touch", "pointerdown"));
      control.style.opacity = "1";
      control.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }));
      expect(activated).not.toHaveBeenCalled();

      // Keyboard activation, and a press on the control once it shows, still work.
      control.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 0 }));
      control.dispatchEvent(pointer("touch", "pointerdown"));
      control.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }));
      expect(activated).toHaveBeenCalledTimes(2);
    } finally {
      control.remove();
    }
  });
});
