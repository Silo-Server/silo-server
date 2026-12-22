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

import { isRightToLeft } from "./direction";
import { isNativeImeComposing } from "./imeComposition";
import { isRestorePending } from "./scrollRestoration";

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
// Rows of content. A toolbar is a row to move through, not a place to start.
const CONTENT_ROW = '[data-nav-group]:not([data-nav-group="toolbar"])';
const ROW_END = "[data-nav-row-end]";
// The page's own link in the sidebar, the chosen pill in a season strip, or the
// selected tab.
const CURRENT = '[aria-current="page"], [aria-current="true"], [role="tab"][aria-selected="true"]';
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
  // A row focusable for scrolling is no stop of its own, even while it loads.
  if (el.tabIndex < 0 || el.matches(":disabled") || el.matches(GROUP)) return false;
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
  const itemsInRows = new Set<Element>();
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
    // In a row a card's links are one stop, even when they differ: an episode's
    // caption also leads to its series.
    if (item.closest(GROUP)?.closest("main")) {
      if (itemsInRows.has(item)) return false;
      itemsInRows.add(item);
      return true;
    }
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
function entryCandidate(
  candidates: HTMLElement[],
  left?: LeftLink,
): { el: HTMLElement; kind: "left" | "start" | "other" } | null {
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
    if (opened && reachable(opened)) return { el: opened, kind: "left" };
    const copy = links.find(reachable);
    if (copy) return { el: copy, kind: "left" };
  }
  const preferred = onScreen.find((el) => el.closest("[data-nav-default]"));
  if (preferred) return { el: preferred, kind: "start" };
  const main = document.querySelector("main");
  const inMain = main ? onScreen.filter((el) => main.contains(el)) : [];
  let pool = inMain.filter((el) => el.closest(CONTENT_ROW));
  const kind = pool.length > 0 ? "start" : "other";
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
  return best && { el: best, kind };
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

/** Focuses `el` the way a remote does: ring shown, and scrolled into view. */
function moveTo(el: HTMLElement, preventScroll = false) {
  // Asked for, as the browser hides the ring after a click.
  el.focus({ focusVisible: true, preventScroll });
  el.dispatchEvent(new CustomEvent(NAV_FOCUS_EVENT, { bubbles: true }));
  keepClearOfEdges(el);
}

/** What a tab shows, once that is on the page. */
function panelOf(tab: Element): Element | null {
  const id = tab.getAttribute("aria-controls");
  return id ? document.getElementById(id) : null;
}

/** Whether `el` is a closed select that `direction` would open. */
function isSelect(el: Element | null, direction: NavDirection): boolean {
  const vertical = direction === "up" || direction === "down";
  return vertical && !!el?.matches('button[role="combobox"][aria-expanded="false"]');
}

/** Whether `el` is the tab at the end of its list that `direction` points past. */
function isEndTab(el: Element | null, direction: NavDirection): boolean {
  if (!el?.matches('[role="tab"]') || direction === "up" || direction === "down") return false;
  const tabs = el.closest('[role="tablist"]')?.querySelectorAll('[role="tab"]:not(:disabled)');
  const forward = direction === (isRightToLeft(document.documentElement) ? "left" : "right");
  return tabs !== undefined && tabs[forward ? tabs.length - 1 : 0] === el;
}

// How long a page that opened may take to show where it starts, before any
// control will do; how long to keep up with rows that arrive late; and when to
// give up.
const LAND_PATIENCE_MS = 2000;
const LAND_SETTLE_MS = 1200;
const LAND_LIMIT_MS = 6000;

function isModified(event: KeyboardEvent): boolean {
  return event.altKey || event.ctrlKey || event.metaKey || event.shiftKey;
}

function boxesOf(els: HTMLElement[]): DOMRect[] {
  return els.map((el) => el.getBoundingClientRect());
}

/** Whether `el` stays put while the page scrolls, like a sticky header. */
function isPinned(el: Element): boolean {
  for (let box: Element | null = el; box && box.tagName !== "MAIN"; box = box.parentElement) {
    const { position } = getComputedStyle(box);
    if (position === "sticky" || position === "fixed") return true;
  }
  return false;
}

/**
 * Up and Down inside the page, one row at a time. A row (`data-nav-group`)
 * between here and the next control in line is never skipped, even when it is
 * too short to reach this column: focus goes to its nearest card.
 */
function nextRow(
  focused: HTMLElement,
  inPage: HTMLElement[],
  direction: NavDirection,
): HTMLElement | undefined {
  const from = focused.getBoundingClientRect();
  const down = direction === "down";
  // How far away a box starts, or null when it does not lie that way.
  const ahead = (box: DOMRect) => {
    const gap = down ? box.top - from.bottom : from.top - box.bottom;
    return gap >= -OVERLAP_TOLERANCE ? gap : null;
  };
  const inLine = inPage[pickNearest(from, boxesOf(inPage), direction)];
  const lineGap = inLine ? ahead(inLine.getBoundingClientRect()) : null;

  let row: Element | null = null;
  let rowGap = Infinity;
  for (const group of new Set(inPage.map((el) => el.closest(GROUP)))) {
    const gap = group && ahead(group.getBoundingClientRect());
    if (gap !== null && gap < rowGap) {
      row = group;
      rowGap = gap;
    }
  }
  if (!row || (lineGap !== null && lineGap < rowGap && !row.contains(inLine ?? null))) {
    return inLine;
  }
  const center = (box: DOMRect) => (box.left + box.right) / 2;
  let best: HTMLElement | undefined;
  let bestOffset = Infinity;
  for (const el of inPage) {
    if (!row.contains(el)) continue;
    const offset = Math.abs(center(el.getBoundingClientRect()) - center(from));
    if (offset < bestOffset) {
      best = el;
      bestOffset = offset;
    }
  }
  return best;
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
  const pick = (pool: HTMLElement[], cone = true) =>
    pool[pickNearest(from, boxesOf(pool), direction, cone)];
  const main = document.querySelector("main");
  const inMain = main?.contains(focused) ?? false;
  // A dialog has no far side of the screen to jump to, so rather than a dead
  // end, take the nearest control that way however far off line. Other surfaces
  // do so for Up and Down only, which is how a remote gets from the far column
  // to a button in the opposite corner.
  const anywhere = scope.matches(DIALOG) || (vertical && scope.matches(SCOPE));
  const farthest = () => (anywhere ? pick(others, false) : undefined);

  if (vertical) {
    // "Explore all" sits between two rows, so a stop there would break the
    // step from row to row. Right from the row's last card reaches it.
    const stops = others.filter((el) => !el.matches(ROW_END));
    // Scrolled down, a pinned header covers rows that are still above. It is the
    // next stop only once the page is back at its top.
    const covered = direction === "up" && window.scrollY > 0;
    const inPage = inMain
      ? stops.filter((el) => {
          if (!main?.contains(el)) return false;
          if (!covered) return true;
          const box = el.getBoundingClientRect();
          return box.bottom <= 0 || box.top >= from.top || !isPinned(el);
        })
      : [];
    // Down reaches the next row even when it is short and sits off to the side.
    // Up does so only at the top, for the header's controls: further down it
    // would skip rows a virtualized list has not mounted.
    const offLine = direction === "down" || window.scrollY <= 0;
    return (
      nextRow(focused, inPage, direction) ??
      (offLine ? pick(inPage, false) : undefined) ??
      pick(inMain ? stops.filter((el) => !main?.contains(el)) : stops) ??
      farthest() ??
      null
    );
  }

  // Sideways, a row's own cards come first: while the row scrolls, the sidebar
  // can briefly sit nearer than the previous card.
  const row = focused.closest(GROUP);
  const inRow = pick(others.filter((el) => row?.contains(el)));
  if (inRow) return inRow;
  const forward = isRightToLeft(document.documentElement) ? "left" : "right";
  if (row && direction === forward) {
    const end = row.closest("section")?.querySelector<HTMLElement>(ROW_END);
    if (end && others.includes(end)) return end;
  }
  // Past the end of a line, only what shares the line or stands beside the page
  // (the sidebar) is sideways of it. A control in another row is not.
  const level = others.filter((el) => {
    if (inMain && !main?.contains(el)) return true;
    const box = el.getBoundingClientRect();
    return !inMain || intervalOverlap(from.top, from.bottom, box.top, box.bottom) > 0;
  });
  return pick(level) ?? farthest() ?? null;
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
