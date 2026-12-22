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
// `data-nav-skip` keeps an element and everything in it out of arrow movement:
// a link whose neighbour already leads to the same place, or a control that
// would change its value as a remote passed over it.
//
// `data-nav-scope` confines movement to a surface over the page or in place of
// it (the video player, a popover, the taste picker), the same way an open modal
// dialog does. Back is the way out.

import { isRightToLeft } from "./direction";
import { isNativeImeComposing } from "./imeComposition";

export type NavDirection = "up" | "down" | "left" | "right";

export interface NavBox {
  left: number;
  top: number;
  right: number;
  bottom: number;
}

const DIRECTIONS: Record<string, NavDirection> = {
  ArrowUp: "up",
  ArrowDown: "down",
  ArrowLeft: "left",
  ArrowRight: "right",
};

// Keys that show the viewer has gone from the mouse to the keyboard or remote.
const KEYBOARD_IN_USE = new Set(["Enter", "Tab", "Escape", "Backspace", "GoBack"]);

const FOCUSABLE =
  'a[href], button, input, select, textarea, summary, [tabindex], [contenteditable="true"]';
// An open <dialog> counts: the player's dialogs are native modal ones.
// The shared Dialog and Sheet carry no aria-modal, so they count by their slot.
export const DIALOG =
  'dialog[open], [role="dialog"][aria-modal="true"], [role="alertdialog"], [data-slot="dialog-content"], [data-slot="sheet-content"]';
const SCOPE = `${DIALOG}, [data-nav-scope]`;
// Focus inside a menu stays there: the arrows the menu doesn't use go nowhere.
const OWN_SCOPE = `${SCOPE}, [role="menu"]`;
const GROUP = "[data-nav-group]";
// The page's own link in the sidebar, or the chosen pill in a season strip.
const CURRENT = '[aria-current="page"], [aria-current="true"]';
/**
 * Fired on an element that an arrow press has just focused, and bubbles. A
 * carousel listens to bring that slide into view: its library follows focus
 * for Tab only.
 */
export const NAV_FOCUS_EVENT = "silo:nav-focus";
const LIST_ITEM = 'li, [role="listitem"]';

// Rings, negative margins and rounding let neighbours overlap by a few pixels
// without either being "behind" the other.
const OVERLAP_TOLERANCE = 8;
// Drifting sideways costs more than travelling forward, so Down from a card
// picks the card below it over a nearer one off to the side.
const ORTHOGONAL_WEIGHT = 2;

function intervalGap(aStart: number, aEnd: number, bStart: number, bEnd: number): number {
  return Math.max(0, bStart - aEnd, aStart - bEnd);
}

function intervalOverlap(aStart: number, aEnd: number, bStart: number, bEnd: number): number {
  return Math.max(0, Math.min(aEnd, bEnd) - Math.max(aStart, bStart));
}

/**
 * How far `to` lies from `from` in `direction`, or null when it is not in that
 * direction at all. Compared in order, lower is nearer:
 *
 * 1. Whether `to` is out of line, sharing none of `from`'s cross axis. Anything
 *    in line wins, so Up from a card reaches the card above it rather than a
 *    sidebar link off to the side that happens to be closer.
 * 2. Distance, where sharing more of the cross axis counts in a candidate's
 *    favour: the card beside this one beats a short sidebar link the same
 *    distance away.
 * 3. Alignment of centres, for exact ties.
 *
 * With `cone` false, an out-of-line box counts however far off to the side it
 * lies.
 */
export function directionalDistance(
  from: NavBox,
  to: NavBox,
  direction: NavDirection,
  cone = true,
): [number, number, number] | null {
  const horizontal = direction === "left" || direction === "right";
  const fromCenter = horizontal ? (from.left + from.right) / 2 : (from.top + from.bottom) / 2;
  const toCenter = horizontal ? (to.left + to.right) / 2 : (to.top + to.bottom) / 2;
  let gap: number;
  switch (direction) {
    case "right":
      gap = to.left - from.right;
      break;
    case "left":
      gap = from.left - to.right;
      break;
    case "down":
      gap = to.top - from.bottom;
      break;
    case "up":
      gap = from.top - to.bottom;
      break;
  }
  const forward = direction === "right" || direction === "down" ? 1 : -1;
  if (gap < -OVERLAP_TOLERANCE || (toCenter - fromCenter) * forward <= 0) return null;

  const [fromStart, fromEnd, toStart, toEnd] = horizontal
    ? [from.top, from.bottom, to.top, to.bottom]
    : [from.left, from.right, to.left, to.right];
  const overlap = intervalOverlap(fromStart, fromEnd, toStart, toEnd);
  const sideways = intervalGap(fromStart, fromEnd, toStart, toEnd);
  // Out of line, it must still lie within 45° of the direction pressed: Down
  // from the corner of a page is not a way to reach the far side of the screen.
  if (cone && overlap === 0 && sideways > Math.max(0, gap)) return null;
  const distance = Math.max(0, gap) + sideways * ORTHOGONAL_WEIGHT - Math.sqrt(overlap);
  const centerOffset = Math.abs((fromStart + fromEnd) / 2 - (toStart + toEnd) / 2);
  return [overlap > 0 ? 0 : 1, distance, centerOffset];
}

function isNearer(a: readonly number[], b: readonly number[]): boolean {
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return (a[i] ?? 0) < (b[i] ?? 0);
  }
  return false;
}

/** Index of the nearest box in `direction`, or -1 when there is none. */
export function pickNearest(
  from: NavBox,
  boxes: NavBox[],
  direction: NavDirection,
  cone = true,
): number {
  let best = -1;
  let bestScore: number[] | null = null;
  boxes.forEach((box, index) => {
    const score = directionalDistance(from, box, direction, cone);
    if (score && (!bestScore || isNearer(score, bestScore))) {
      best = index;
      bestScore = score;
    }
  });
  return best;
}

function isTextEntry(el: Element): boolean {
  if (el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) return true;
  if (el instanceof HTMLElement && el.isContentEditable) return true;
  return false;
}

// Inputs that use Up and Down too: a radio group moves its selection, the
// rest step a number or a date or time segment.
const INPUTS_OWNING_ALL_ARROWS = new Set([
  "radio",
  "number",
  "date",
  "time",
  "datetime-local",
  "month",
  "week",
]);

// Inputs that keep Left and Right to move a caret or step a slider. A slider
// hands Up and Down on, because they are a remote's only way off it.
const INPUTS_OWNING_LEFT_RIGHT = new Set([
  "text",
  "search",
  "email",
  "url",
  "tel",
  "password",
  "range",
]);

/**
 * Whether the focused element uses this arrow itself. A text field keeps Left
 * and Right for its caret but hands Up and Down on, so a remote can leave the
 * search box for the results below it. A checkbox or a button input has no
 * caret and keeps no arrows.
 */
function ownsArrow(el: Element, direction: NavDirection): boolean {
  if (isTextEntry(el)) return true;
  if (el instanceof HTMLMediaElement) return true;
  if (el instanceof HTMLInputElement) {
    if (INPUTS_OWNING_ALL_ARROWS.has(el.type)) return true;
    if (INPUTS_OWNING_LEFT_RIGHT.has(el.type)) return direction === "left" || direction === "right";
  }
  return false;
}

function isVisible(el: HTMLElement): boolean {
  if (
    typeof el.checkVisibility === "function" &&
    // The older option names are the only ones Chromium before 121 reads,
    // which some TV browsers still ship.
    !el.checkVisibility({
      opacityProperty: true,
      visibilityProperty: true,
      checkOpacity: true,
      checkVisibilityCSS: true,
    })
  ) {
    return false;
  }
  // Visually hidden controls (a skip link) measure one pixel until focused.
  const rect = el.getBoundingClientRect();
  return rect.width > 1 && rect.height > 1;
}

function isCandidate(el: HTMLElement): boolean {
  if (el.tabIndex < 0 || el.matches(":disabled")) return false;
  if (el.closest('[inert], [aria-hidden="true"], [data-nav-skip]')) return false;
  return isVisible(el);
}

function collectCandidates(scope: Element): HTMLElement[] {
  const found = Array.from(scope.querySelectorAll<HTMLElement>(FOCUSABLE)).filter(isCandidate);
  // A focusable container (a scrollable row given tabindex for keyboard
  // scrolling) is not itself a stop when it holds stops of its own; it would
  // otherwise win every move into its row.
  const set = new Set(found);
  const containers = new Set<HTMLElement>();
  for (const el of found) {
    for (let parent = el.parentElement; parent && parent !== scope; parent = parent.parentElement) {
      if (set.has(parent)) containers.add(parent);
    }
  }
  // A card links its poster, title and year to the same page. Those are one
  // stop, the first (the poster), or Down would take three presses per row.
  const hrefsByItem = new Map<Element, Set<string>>();
  return found.filter((el) => {
    if (
      containers.has(el) &&
      !(el instanceof HTMLAnchorElement || el instanceof HTMLButtonElement)
    ) {
      return false;
    }
    if (!(el instanceof HTMLAnchorElement)) return true;
    const item = el.closest(LIST_ITEM);
    if (!item) return true;
    const hrefs = hrefsByItem.get(item) ?? new Set<string>();
    hrefsByItem.set(item, hrefs);
    if (hrefs.has(el.href)) return false;
    hrefs.add(el.href);
    return true;
  });
}

/**
 * A row scrolls its cards out of sight rather than off the page. Those cards
 * are stops only from inside the row, where moving onto one scrolls it in;
 * from outside, one hidden off to the left would otherwise look like the
 * nearest thing left of the sidebar.
 */
function reachableFrom(focusedGroup: Element | null, el: Element): boolean {
  const group = el.closest(GROUP);
  if (!group || group === focusedGroup) return true;
  const box = el.getBoundingClientRect();
  const visible = group.getBoundingClientRect();
  return (
    intervalOverlap(box.left, box.right, visible.left, visible.right) > 0 &&
    intervalOverlap(box.top, box.bottom, visible.top, visible.bottom) > 0
  );
}

/**
 * Whether `el` sits in a group that runs alongside `from` rather than above or
 * below it. The sidebar's lower links are not "down" from the page beside it.
 */
function isAlongside(from: NavBox, el: Element, focusedGroup: Element | null): boolean {
  const group = el.closest(GROUP);
  if (!group || group === focusedGroup) return false;
  const box = group.getBoundingClientRect();
  return (
    intervalOverlap(from.top, from.bottom, box.top, box.bottom) > OVERLAP_TOLERANCE &&
    intervalOverlap(from.left, from.right, box.left, box.right) === 0
  );
}

function activeScope(active: Element | null): Element {
  const own = active?.closest(OWN_SCOPE);
  if (own) return own;
  const open = document.querySelectorAll(SCOPE);
  return open[open.length - 1] ?? document.body;
}

/** The link that left a page: its address, and which of the page's links to it. */
interface LeftLink {
  href: string;
  nth: number;
}

/** The history entry on screen, by the key React Router stamps on it. */
function historyEntryKey(): string {
  const key: unknown = window.history.state?.key;
  return typeof key === "string" ? key : "";
}

function linksTo(href: string): HTMLAnchorElement[] {
  return Array.from(document.links).filter(
    (el): el is HTMLAnchorElement => el instanceof HTMLAnchorElement && el.href === href,
  );
}

/**
 * Where focus enters a page: the link this page was left by, when Back has
 * returned to it, then the page's own starting point (`data-nav-default`,
 * such as a title's Play button) when one is on screen, otherwise the first
 * card of the page's rows, otherwise the first stop reading top to bottom,
 * preferring the page over its chrome.
 */
function entryCandidate(candidates: HTMLElement[], left?: LeftLink): HTMLElement | null {
  // On screen, and not a card its row has scrolled out of sight.
  const onScreen = candidates.filter((el) => {
    const rect = el.getBoundingClientRect();
    return (
      rect.bottom > 0 &&
      rect.top < window.innerHeight &&
      rect.right > 0 &&
      rect.left < window.innerWidth &&
      reachableFrom(null, el)
    );
  });
  if (left) {
    // A title can sit in several rows; prefer the copy that was opened. Its row
    // is back at the start, so the card may be scrolled out of it: only the
    // row has to be on screen, and focus scrolls the card in.
    const reachable = (el: HTMLElement | undefined) => {
      if (!el || !candidates.includes(el)) return false;
      const rect = el.getBoundingClientRect();
      return rect.bottom > 0 && rect.top < window.innerHeight;
    };
    const links = linksTo(left.href);
    const opened = links[left.nth];
    if (opened && reachable(opened)) return opened;
    const copy = links.find(reachable);
    if (copy) return copy;
  }
  const preferred = onScreen.find((el) => el.closest("[data-nav-default]"));
  if (preferred) return preferred;
  const main = document.querySelector("main");
  const inMain = main ? onScreen.filter((el) => main.contains(el)) : [];
  let pool = inMain.filter((el) => el.closest(GROUP));
  if (pool.length === 0) pool = inMain;
  if (pool.length === 0) pool = onScreen;
  // Reading order: the top row, then its inline start, which is the right
  // edge in a right-to-left layout.
  const rtl = isRightToLeft(document.documentElement);
  let best: HTMLElement | null = null;
  let bestRect: DOMRect | null = null;
  for (const el of pool) {
    const rect = el.getBoundingClientRect();
    if (
      !bestRect ||
      rect.top < bestRect.top ||
      (rect.top === bestRect.top && (rtl ? rect.right > bestRect.right : rect.left < bestRect.left))
    ) {
      best = el;
      bestRect = rect;
    }
  }
  return best;
}

// Focus scrolling stops as soon as an element is inside the viewport, which
// leaves a row flush with the top edge and its heading out of sight.
const EDGE_MARGIN = 96;

function keepClearOfEdges(el: HTMLElement) {
  // Only the page scrolls this way; the sidebar, dialogs and the player do not.
  if (!document.querySelector("main")?.contains(el)) return;
  const rect = el.getBoundingClientRect();
  const room = window.innerHeight - EDGE_MARGIN * 2;
  if (rect.height > room) return;
  if (rect.top < EDGE_MARGIN) {
    window.scrollBy({ top: rect.top - EDGE_MARGIN });
  } else if (rect.bottom > window.innerHeight - EDGE_MARGIN) {
    window.scrollBy({ top: rect.bottom - (window.innerHeight - EDGE_MARGIN) });
  }
}

function isModified(event: KeyboardEvent): boolean {
  return event.altKey || event.ctrlKey || event.metaKey || event.shiftKey;
}

/** The control among `others` that an arrow press moves to from `focused`. */
function nearestTo(
  focused: HTMLElement,
  others: HTMLElement[],
  direction: NavDirection,
  scope: Element,
): HTMLElement | null {
  const vertical = direction === "up" || direction === "down";
  const from = focused.getBoundingClientRect();
  const pick = (pool: HTMLElement[], cone = true) => {
    const boxes = pool.map((el) => el.getBoundingClientRect());
    return pool[pickNearest(from, boxes, direction, cone)];
  };

  // Sideways, a row's own cards come first: while the row scrolls, the sidebar
  // can briefly sit nearer than the previous card. Up and Down stay in the page
  // before reaching for the chrome around it.
  const home = vertical ? document.querySelector("main") : focused.closest(GROUP);
  const near = home?.contains(focused) ? others.filter((el) => home.contains(el)) : [];
  // Down reaches the next row of the page even when it is short and sits off to
  // the side. Up does so only at the top, for the header's controls: further
  // down it would skip rows a virtualized list has not mounted.
  const offLine = direction === "down" || (direction === "up" && window.scrollY <= 0);
  // A dialog has no far side of the screen to jump to, so rather than a dead
  // end, take the nearest control that way however far off line. Other surfaces
  // do so for Up and Down only, which is how a remote gets from the far column
  // to a button in the opposite corner.
  const anywhere = scope.matches(DIALOG) || (vertical && scope.matches(SCOPE));
  return (
    pick(near) ??
    (offLine ? pick(near, false) : undefined) ??
    pick(others) ??
    (anywhere ? pick(others, false) : undefined) ??
    null
  );
}

// Whether a mouse or wheel was used last, and whether a press gave the focused
// element its focus. `:focus-visible` can't answer that: Chrome turns it on for
// a clicked button as soon as any key goes down.
let pointerLast = false;
let focusedByPress = false;

/**
 * Whether the viewer is using the mouse: it was used last, and nothing holds
 * focus except by being clicked. The player's own arrow shortcuts apply then.
 */
export function isMouseInUse(): boolean {
  const active = document.activeElement;
  return pointerLast && (focusedByPress || !active || active === document.body);
}

/** Moves on from the mouse, for input that sends no key of its own. */
export function leaveMouse() {
  pointerLast = false;
}

/** Whether the arrow would scroll the page or a scroll area around `el`. */
function canScroll(el: Element | null, direction: NavDirection): boolean {
  const vertical = direction === "up" || direction === "down";
  const root = document.documentElement;
  for (let box = el ?? root; ; box = box.parentElement ?? root) {
    const overflow = getComputedStyle(box)[vertical ? "overflowY" : "overflowX"];
    if (box === root || overflow === "auto" || overflow === "scroll") {
      const at = vertical ? box.scrollTop : box.scrollLeft;
      const room = vertical
        ? box.scrollHeight - box.clientHeight
        : box.scrollWidth - box.clientWidth;
      // scrollLeft runs from 0 down to -room in a right-to-left box.
      const [min, max] = at < 0 ? [-room, 0] : [0, room];
      const back = direction === "up" || direction === "left";
      if (room > 1 && (back ? at > min + 1 : at < max - 1)) return true;
    }
    if (box === root) return false;
  }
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
  let pressing = false;

  const onPointer = (event: Event) => {
    pointerLast = true;
    pressing = event.type === "pointerdown";
  };
  const onFocusIn = (event: FocusEvent) => {
    const target = event.target;
    if (!(target instanceof HTMLElement)) return;
    focusedByPress = pressing;
    const group = target.closest(GROUP);
    if (group) lastInGroup.set(group, { el: target, entry: historyEntryKey() });
  };
  // Enter on a link clicks it. Captured, so it runs before the router moves on
  // to the next history entry.
  const onClick = (event: MouseEvent) => {
    const link = event.target instanceof Element ? event.target.closest("a") : null;
    if (!link?.href) return;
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
    if (!focused || parked || !isVisible(focused)) {
      next = entryCandidate(candidates, leftByEntry.get(historyEntryKey()));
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
      } else if (group && group !== focusedGroup) {
        const last = lastInGroup.get(group);
        const remembered = last?.entry === historyEntryKey() ? last.el : undefined;
        const current = group.querySelector<HTMLElement>(CURRENT);
        if (remembered && others.includes(remembered)) next = remembered;
        else if (current && others.includes(current)) next = current;
        // A select opens on Up and Down, so coming back to one that sits alone
        // beside the sidebar would leave no way into the page.
        if (vertical || focused.matches('[role="combobox"]')) {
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
    // Asked for, as the browser hides the ring after a click.
    next.focus({ focusVisible: true });
    next.dispatchEvent(new CustomEvent(NAV_FOCUS_EVENT, { bubbles: true }));
    keepClearOfEdges(next);
  };

  // Captured, so a key that something else handles still counts.
  const onAnyKey = (event: KeyboardEvent) => {
    pressing = false;
    if (KEYBOARD_IN_USE.has(event.key)) pointerLast = false;
  };

  window.addEventListener("keydown", onAnyKey, true);
  window.addEventListener("keydown", onKeyDown);
  document.addEventListener("focusin", onFocusIn);
  document.addEventListener("click", onClick, true);
  document.addEventListener("pointerdown", onPointer, true);
  document.addEventListener("wheel", onPointer, { capture: true, passive: true });
  return () => {
    window.removeEventListener("keydown", onAnyKey, true);
    window.removeEventListener("keydown", onKeyDown);
    document.removeEventListener("focusin", onFocusIn);
    document.removeEventListener("click", onClick, true);
    document.removeEventListener("pointerdown", onPointer, true);
    document.removeEventListener("wheel", onPointer, { capture: true });
  };
}
