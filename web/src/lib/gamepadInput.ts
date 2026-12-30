// A game controller as a remote. Browsers send no keys for one, so its D-pad and
// left stick are turned into arrow keys, A into Enter and B into Back. They run
// through the same handlers as a real key (see spatialNavigation).

import { steerFromController } from "./spatialNavigation";

const A = 0;
const B = 1;
const DPAD_UP = 12;
const DPAD_DOWN = 13;
const DPAD_LEFT = 14;
const DPAD_RIGHT = 15;

const STICK_THRESHOLD = 0.5;
const REPEAT_DELAY_MS = 400;
const REPEAT_EVERY_MS = 130;
const SCROLL_STEP_PX = 120;

const FIELD = "input, textarea, select, [contenteditable]";
const ACTIVATES = 'a[href], button, summary, [role="button"], input[type="checkbox"]';

/** The key a controller is holding down, or null. One at a time is enough. */
function heldKey(pad: Pick<Gamepad, "axes" | "buttons">): string | null {
  const down = (index: number) => pad.buttons[index]?.pressed ?? false;
  if (down(A)) return "Enter";
  if (down(B)) return "GoBack";
  if (down(DPAD_UP)) return "ArrowUp";
  if (down(DPAD_DOWN)) return "ArrowDown";
  if (down(DPAD_LEFT)) return "ArrowLeft";
  if (down(DPAD_RIGHT)) return "ArrowRight";
  const [x = 0, y = 0] = pad.axes;
  if (Math.max(Math.abs(x), Math.abs(y)) < STICK_THRESHOLD) return null;
  if (Math.abs(x) > Math.abs(y)) return x > 0 ? "ArrowRight" : "ArrowLeft";
  return y > 0 ? "ArrowDown" : "ArrowUp";
}

/** Presses a key on the focused control, and returns what releases it. */
function press(held: string, repeat: boolean): () => void {
  steerFromController();
  document.documentElement.dataset.controller = "";
  const target = document.activeElement ?? document.body;
  // In a field GoBack edits the text; Escape is what leaves it.
  const key = held === "GoBack" && target.matches(FIELD) ? "Escape" : held;
  const unclaimed = target.dispatchEvent(
    new KeyboardEvent("keydown", { key, repeat, bubbles: true, cancelable: true }),
  );
  // Buttons that repeat while held stop on the release. The press may have
  // removed its target, by opening a page.
  const release = () => {
    const to = target.isConnected ? target : document.body;
    to.dispatchEvent(new KeyboardEvent("keyup", { key, bubbles: true }));
  };
  if (!unclaimed) return release;
  // The browser does nothing itself for a key made in script.
  if (key === "Enter") {
    if (target instanceof HTMLElement && target.matches(ACTIVATES)) target.click();
    else if (target instanceof HTMLInputElement) target.form?.requestSubmit();
  } else if (key === "ArrowUp" || key === "ArrowDown") {
    window.scrollBy({ top: key === "ArrowDown" ? SCROLL_STEP_PX : -SCROLL_STEP_PX });
  }
  return release;
}

/** Installs controller input and returns its uninstaller. */
export function installGamepadInput(): () => void {
  let frame = 0;
  let held: string | null = null;
  let repeatAt = 0;
  let release: (() => void) | null = null;

  const letGo = () => {
    release?.();
    release = null;
    held = null;
  };
  const poll = (now: number) => {
    const pads = navigator.getGamepads().filter((pad) => pad !== null);
    if (pads.length === 0) {
      frame = 0;
      letGo();
      return;
    }
    frame = requestAnimationFrame(poll);
    let key: string | null = null;
    for (const pad of pads) key ??= heldKey(pad);
    if (key !== held) {
      letGo();
      held = key;
      repeatAt = now + REPEAT_DELAY_MS;
      // A controller also reports to a window behind another one.
      if (key && document.hasFocus()) release = press(key, false);
    } else if (key?.startsWith("Arrow") && now >= repeatAt && document.hasFocus()) {
      repeatAt = now + REPEAT_EVERY_MS;
      release = press(key, true);
    }
  };
  // Browsers announce a controller at its first button press.
  const start = () => {
    if (!frame) frame = requestAnimationFrame(poll);
  };

  const onPointer = () => {
    delete document.documentElement.dataset.controller;
  };

  window.addEventListener("gamepadconnected", start);
  document.addEventListener("pointerdown", onPointer, true);
  return () => {
    window.removeEventListener("gamepadconnected", start);
    document.removeEventListener("pointerdown", onPointer, true);
    cancelAnimationFrame(frame);
    letGo();
  };
}
