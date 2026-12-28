// Which control an arrow press or an opened page puts focus on (see
// spatialNavigation, which also describes the attributes used here).

import { isRightToLeft } from "./direction";
import {
  intervalOverlap,
  OVERLAP_TOLERANCE,
  pickNearest,
  type NavBox,
  type NavDirection,
} from "./spatialGeometry";

const FOCUSABLE =
  'a[href], button, input, select, textarea, summary, [tabindex], [contenteditable="true"]';
// An open <dialog> counts: the player's dialogs are native modal ones.
// The shared Dialog and Sheet carry no aria-modal, so they count by their slot.
export const DIALOG =
  'dialog[open], [role="dialog"][aria-modal="true"], [role="alertdialog"], [data-slot="dialog-content"], [data-slot="sheet-content"]';
const SCOPE = `${DIALOG}, [data-nav-scope]`;
// Focus inside a menu stays there: the arrows the menu doesn't use go nowhere.
const OWN_SCOPE = `${SCOPE}, [role="menu"]`;
export const GROUP = "[data-nav-group]";
// Rows of content. A toolbar is a row to move through, not a place to start.
const CONTENT_ROW = '[data-nav-group]:not([data-nav-group="toolbar"])';
const ROW_END = "[data-nav-row-end]";
// The page's own link in the sidebar, the chosen pill in a season strip, or the
// selected tab.
export const CURRENT =
  '[aria-current="page"], [aria-current="true"], [role="tab"][aria-selected="true"]';
/**
 * Fired on an element that an arrow press has just focused, and bubbles. A
 * carousel listens to bring that slide into view: its library follows focus
 * for Tab only.
 */
export const NAV_FOCUS_EVENT = "silo:nav-focus";
const LIST_ITEM = 'li, [role="listitem"]';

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
export function ownsArrow(el: Element, direction: NavDirection): boolean {
  if (isTextEntry(el)) return true;
  if (el instanceof HTMLMediaElement) return true;
  if (el instanceof HTMLInputElement) {
    if (INPUTS_OWNING_ALL_ARROWS.has(el.type)) return true;
    if (INPUTS_OWNING_LEFT_RIGHT.has(el.type)) return direction === "left" || direction === "right";
  }
  return false;
}

export function isVisible(el: HTMLElement): boolean {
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

export function collectCandidates(scope: Element): HTMLElement[] {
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
export function reachableFrom(focusedGroup: Element | null, el: Element): boolean {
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
export function isAlongside(from: NavBox, el: Element, focusedGroup: Element | null): boolean {
  const group = el.closest(GROUP);
  if (!group || group === focusedGroup) return false;
  const box = group.getBoundingClientRect();
  return (
    intervalOverlap(from.top, from.bottom, box.top, box.bottom) > OVERLAP_TOLERANCE &&
    intervalOverlap(from.left, from.right, box.left, box.right) === 0
  );
}

export function activeScope(active: Element | null): Element {
  const own = active?.closest(OWN_SCOPE);
  if (own) return own;
  const open = document.querySelectorAll(SCOPE);
  return open[open.length - 1] ?? document.body;
}

/** The link that left a page: its address, and which of the page's links to it. */
export interface LeftLink {
  href: string;
  nth: number;
}

/** The history entry on screen, by the key React Router stamps on it. */
export function historyEntryKey(): string {
  const key: unknown = window.history.state?.key;
  return typeof key === "string" ? key : "";
}

export function linksTo(href: string): HTMLAnchorElement[] {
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
export function entryCandidate(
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
export function moveTo(el: HTMLElement, preventScroll = false) {
  // Asked for, as the browser hides the ring after a click.
  el.focus({ focusVisible: true, preventScroll });
  el.dispatchEvent(new CustomEvent(NAV_FOCUS_EVENT, { bubbles: true }));
  keepClearOfEdges(el);
}

/** What a tab shows, once that is on the page. */
export function panelOf(tab: Element): Element | null {
  const id = tab.getAttribute("aria-controls");
  return id ? document.getElementById(id) : null;
}

/** Whether `el` is a closed select that `direction` would open. */
export function isSelect(el: Element | null, direction: NavDirection): boolean {
  const vertical = direction === "up" || direction === "down";
  return vertical && !!el?.matches('button[role="combobox"][aria-expanded="false"]');
}

/** Whether `el` is the tab at the end of its list that `direction` points past. */
export function isEndTab(el: Element | null, direction: NavDirection): boolean {
  if (!el?.matches('[role="tab"]') || direction === "up" || direction === "down") return false;
  const tabs = el.closest('[role="tablist"]')?.querySelectorAll('[role="tab"]:not(:disabled)');
  const forward = direction === (isRightToLeft(document.documentElement) ? "left" : "right");
  return tabs !== undefined && tabs[forward ? tabs.length - 1 : 0] === el;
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
export function nearestTo(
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

/** Whether the arrow would scroll the page or a scroll area around `el`. */
export function canScroll(el: Element | null, direction: NavDirection): boolean {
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
