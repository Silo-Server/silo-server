// Arrow-key focus movement for TV remotes and D-pads.
//
// An HTPC remote sends arrows, Enter and Back, and nothing else. Tab order
// cannot reach the card two rows down, so the arrows move focus to the nearest
// focusable element in the pressed direction, measured on screen. The engine
// works over the elements that are already focusable; components opt into
// nothing except, for rows, `data-nav-group` (see below).
//
// Components keep every arrow they already own. The listener sits on window,
// so it runs after React handlers and every document listener, and it acts
// only on events none of them prevented: menus, sliders, tab lists and the
// player claim their arrows first and this never sees them.
//
// `data-nav-group` marks a row. Entering a row from outside returns to the
// card last focused in it, the way TV apps do, instead of whichever card
// happens to sit nearest the element being left.
//
// `data-nav-default` marks where a page starts: Play on a title, the first card
// of a grid. A page of rows needs none, as it starts on its first row.
//
// `data-nav-row-end` marks a row's "Explore all", reached with Right from the
// row's last card.
//
// `data-nav-skip` keeps an element and everything in it out of arrow movement:
// a link whose neighbour already leads to the same place, or a control that
// would change its value as a remote passed over it.
//
// `data-nav-scope` confines movement to a surface over the page or in place of
// it (the video player, a popover, the taste picker), the same way an open modal
// dialog does. Back is the way out.

import { isNativeImeComposing } from "./imeComposition";
import { isRestorePending } from "./scrollRestoration";
import type { NavDirection } from "./spatialGeometry";
import {
  activeScope,
  canScroll,
  collectCandidates,
  CURRENT,
  entryCandidate,
  GROUP,
  historyEntryKey,
  isAlongside,
  isEndTab,
  isSelect,
  isVisible,
  type LeftLink,
  linksTo,
  moveTo,
  nearestTo,
  ownsArrow,
  panelOf,
  reachableFrom,
} from "./spatialTargets";

const DIRECTIONS: Record<string, NavDirection> = {
  ArrowUp: "up",
  ArrowDown: "down",
  ArrowLeft: "left",
  ArrowRight: "right",
};

// Keys that show the viewer has gone from the mouse to the keyboard or remote.
const KEYBOARD_IN_USE = new Set(["Enter", "Tab", "Escape", "Backspace", "GoBack"]);

// How long a page that opened may take to show where it starts, before any
// control will do; how long to keep up with rows that arrive late; and when to
// give up.
const LAND_PATIENCE_MS = 2000;
const LAND_SETTLE_MS = 1200;
const LAND_LIMIT_MS = 6000;

function isModified(event: KeyboardEvent): boolean {
  return event.altKey || event.ctrlKey || event.metaKey || event.shiftKey;
}

// Whether a mouse or wheel was used last, and whether a press gave the focused
// element its focus. `:focus-visible` can't answer that: Chrome turns it on for
// a clicked button as soon as any key goes down.
let pointerLast = false;
let focusedByPress = false;
// Whether the viewer moves around with arrows or a controller. Only then does a
// page that opens take focus: someone using a mouse or Tab keeps the browser's
// usual behavior.
let steering = false;

let land: ((panel?: Element) => void) | null = null;

/** Called when a page has opened, so focus can land on where it starts. */
export function pageOpened() {
  land?.();
}

/**
 * Whether the viewer is using the mouse: it was used last, and nothing holds
 * focus except by being clicked. The player's own arrow shortcuts apply then.
 */
export function isMouseInUse(): boolean {
  const active = document.activeElement;
  return pointerLast && (focusedByPress || !active || active === document.body);
}

/** Moves on from the mouse, for a controller, which sends no key of its own. */
export function steerFromController() {
  pointerLast = false;
  steering = true;
}

/**
 * Installs arrow-key navigation on `window` and returns its uninstaller.
 *
 * Arrows with nothing focused move focus into the page. After a click or the
 * wheel, an arrow that can scroll still does, so a desktop reader keeps Up and
 * Down. Left and Right have nothing to scroll on most pages and move focus,
 * which also hands Up and Down back to navigation.
 */
export function installSpatialNavigation(): () => void {
  // With the history entry it was focused on. The sidebar outlives the page, and
  // on another page its current link is the better way in.
  const lastInGroup = new WeakMap<Element, { el: HTMLElement; entry: string }>();
  // Where a sideways press entered a group from, so the opposite press goes
  // back: Left to the sidebar and Right again returns to the same card.
  const enteredFrom = new WeakMap<Element, { origin: HTMLElement; back: NavDirection }>();
  const leftByEntry = new Map<string, LeftLink>();
  let lastInPage: { el: HTMLElement; entry: string } | null = null;
  let pressing = false;
  let enterHeld = false;

  /** Where the page was last used, or where it starts. */
  const pageEntry = (candidates: HTMLElement[]) => {
    const main = document.querySelector("main");
    const inMain = candidates.filter((el) => main?.contains(el));
    if (lastInPage?.entry === historyEntryKey() && inMain.includes(lastInPage.el)) {
      return lastInPage.el;
    }
    return entryCandidate(inMain)?.el;
  };

  let landing = 0;
  const stopLanding = () => {
    window.clearTimeout(landing);
    landing = 0;
  };
  // A page fills in over a moment, so this waits for where it starts, and moves
  // up if an earlier row arrives late. Any key or press ends it.
  const landOnPage = (panel?: Element) => {
    if (!steering) return;
    const before = document.activeElement;
    // Focus kept inside the page is deliberate (a season chosen from the strip),
    // and so is a field being typed in.
    if (!panel && before?.closest("main, input, textarea, select") && before.tagName !== "MAIN") {
      return;
    }
    stopLanding();
    const started = performance.now();
    let placed: HTMLElement | null = null;
    let settled = Infinity;
    const step = () => {
      landing = 0;
      const now = performance.now();
      const active = document.activeElement;
      // Something else took focus, such as a dialog.
      // (A menu that closes hands focus back to the button that opened it.)
      const expected = !active || active === document.body || active === before;
      const fromMenu = !active?.closest("main") && active?.matches('[aria-haspopup="menu"]');
      if (!expected && active !== placed && !fromMenu) return;
      const scope = activeScope(null);
      const main = document.querySelector("main");
      if (scope !== document.body && !scope.contains(main)) return;
      // Held down, Enter would repeat on whatever took focus and start playback.
      if (!enterHeld && !isRestorePending()) {
        const area = panel?.isConnected ? panel : main;
        const candidates = collectCandidates(scope).filter((el) => area?.contains(el));
        const left = panel ? undefined : leftByEntry.get(historyEntryKey());
        const entry = entryCandidate(candidates, left);
        const patient = now - started < LAND_PATIENCE_MS;
        const wanted = left ? entry?.kind === "left" : entry?.kind === "start";
        if (entry && entry.el !== placed && (wanted || !patient)) {
          placed = entry.el;
          moveTo(placed, true);
          settled = Math.min(settled, now + LAND_SETTLE_MS);
          if (entry.kind === "left") return;
        }
      }
      if (now < Math.min(settled, started + LAND_LIMIT_MS)) landing = window.setTimeout(step, 80);
    };
    landing = window.setTimeout(step, 0);
  };
  land = landOnPage;

  const onPointer = (event: Event) => {
    pointerLast = true;
    pressing = event.type === "pointerdown";
    if (pressing) steering = false;
    stopLanding();
  };
  const onFocusIn = (event: FocusEvent) => {
    const target = event.target;
    if (!(target instanceof HTMLElement)) return;
    focusedByPress = pressing;
    const group = target.closest(GROUP);
    if (group) lastInGroup.set(group, { el: target, entry: historyEntryKey() });
    if (target.closest("main") && target.tagName !== "MAIN") {
      lastInPage = { el: target, entry: historyEntryKey() };
    }
  };
  // Enter on a link clicks it. Captured, so it runs before the router moves on
  // to the next history entry.
  const onClick = (event: MouseEvent) => {
    const target = event.target instanceof Element ? event.target : null;
    // Choosing a tab opens what it holds, as opening a page does.
    const tab = target?.closest('[role="tab"]');
    if (tab) landOnPage(panelOf(tab) ?? undefined);
    const link = target?.closest("a");
    // Back returns to where the page was left, not to the sidebar.
    if (!link?.href || !link.closest("main")) return;
    leftByEntry.set(historyEntryKey(), {
      href: link.href,
      nth: linksTo(link.href).indexOf(link),
    });
  };
  const onKeyDown = (event: KeyboardEvent) => {
    const direction = DIRECTIONS[event.key];
    if (!direction || event.defaultPrevented || isModified(event)) return;
    // Up and Down pick an input method's candidate while it composes.
    if (isNativeImeComposing(event)) return;

    const active = document.activeElement;
    const focused = active instanceof HTMLElement && active !== document.body ? active : null;
    if (focused && ownsArrow(focused, direction)) return;
    if (isMouseInUse() && canScroll(focused, direction)) return;

    const scope = activeScope(focused);
    const candidates = collectCandidates(scope);
    let next: HTMLElement | null;
    // Focus parked on a region (the page after a skip link, a dialog as it
    // opens) has no direction to move in, as everything is inside it.
    const parked =
      focused !== null && focused.tabIndex < 0 && candidates.some((el) => focused.contains(el));
    const panel = direction === "down" && focused?.matches('[role="tab"]') && panelOf(focused);
    if (!focused || parked || !isVisible(focused)) {
      next = entryCandidate(candidates, leftByEntry.get(historyEntryKey()))?.el ?? null;
    } else if (panel && candidates.some((el) => panel.contains(el))) {
      next = entryCandidate(candidates.filter((el) => panel.contains(el)))?.el ?? null;
    } else {
      const focusedGroup = focused.closest(GROUP);
      const vertical = direction === "up" || direction === "down";
      const from = focused.getBoundingClientRect();
      const others = candidates.filter(
        (el) =>
          el !== focused &&
          reachableFrom(focusedGroup, el) &&
          !(vertical && isAlongside(from, el, focusedGroup)),
      );
      next = nearestTo(focused, others, direction, scope);
      const group = next?.closest(GROUP);
      const entry = focusedGroup && enteredFrom.get(focusedGroup);
      if (next && group !== focusedGroup && entry?.back === direction) {
        if (others.includes(entry.origin)) next = entry.origin;
        else if (!focused.closest("main")) next = pageEntry(others) ?? next;
      } else if (next?.closest("main") && !vertical && focusedGroup && !focused.closest("main")) {
        // Out of the sidebar, to where the page was last used or where it starts.
        next = pageEntry(others) ?? next;
      } else if (group && group !== focusedGroup) {
        const last = lastInGroup.get(group);
        const remembered = last?.entry === historyEntryKey() ? last.el : undefined;
        const current = group.querySelector<HTMLElement>(CURRENT);
        if (remembered && others.includes(remembered)) next = remembered;
        // A tab list keeps its tabs out of the Tab order until focus is inside.
        else if (current && (others.includes(current) || current.role === "tab")) next = current;
        if (vertical) {
          enteredFrom.delete(group);
        } else {
          enteredFrom.set(group, {
            origin: focused,
            back: direction === "left" ? "right" : "left",
          });
        }
      }
    }
    // Nothing that way: let the arrow scroll, which also brings a virtualized
    // list's next rows into the DOM for the following press.
    if (!next) return;

    event.preventDefault();
    pointerLast = false;
    steering = true;
    moveTo(next);
  };

  // Captured, so a key that something else handles still counts.
  const onAnyKey = (event: KeyboardEvent) => {
    pressing = false;
    if (event.key === "Tab") steering = false;
    if (!event.repeat) stopLanding();
    // Only a real key is released again; a controller's is not.
    if (event.key === "Enter" && event.isTrusted) enterHeld = true;
    // Two controls take arrows a remote needs to move on. A tab list wraps at
    // its ends, past what stands beside it, such as a library's Shuffle. A
    // closed select opens on Up and Down, which Enter does too.
    const direction = DIRECTIONS[event.key];
    const active = document.activeElement;
    if (steering && direction && (isEndTab(active, direction) || isSelect(active, direction))) {
      onKeyDown(event);
      if (event.defaultPrevented) event.stopPropagation();
    }
    if (KEYBOARD_IN_USE.has(event.key)) pointerLast = false;
  };

  const onRelease = (event: Event) => {
    if (!(event instanceof KeyboardEvent) || event.key === "Enter") enterHeld = false;
  };

  window.addEventListener("keydown", onAnyKey, true);
  window.addEventListener("keyup", onRelease, true);
  window.addEventListener("blur", onRelease);
  window.addEventListener("keydown", onKeyDown);
  document.addEventListener("focusin", onFocusIn);
  document.addEventListener("click", onClick, true);
  document.addEventListener("pointerdown", onPointer, true);
  document.addEventListener("wheel", onPointer, { capture: true, passive: true });
  return () => {
    stopLanding();
    land = null;
    window.removeEventListener("keydown", onAnyKey, true);
    window.removeEventListener("keyup", onRelease, true);
    window.removeEventListener("blur", onRelease);
    window.removeEventListener("keydown", onKeyDown);
    document.removeEventListener("focusin", onFocusIn);
    document.removeEventListener("click", onClick, true);
    document.removeEventListener("pointerdown", onPointer, true);
    document.removeEventListener("wheel", onPointer, { capture: true });
  };
}
