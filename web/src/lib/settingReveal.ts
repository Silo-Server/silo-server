/**
 * Takes someone who picked a setting in search to its row: scrolls there,
 * marks it for a moment and moves focus to it.
 *
 * Search passes the setting's visible label in the navigation state, and the
 * row is found by that text. Search and page read the label from the same
 * message, so they agree in every language, and no page has to register its
 * rows.
 *
 * Some rows show only while another setting is on. The registries list a page's
 * settings in page order, so the closest listed one above a missing row is
 * its switch or its section: the page goes there, without marking it.
 */
import type { SettingsSearchEntry, SettingsSearchItem } from "@/components/settings/settingsSearch";
import { motionScrollBehavior } from "@/hooks/usePrefersReducedMotion";

/** Navigation state that asks the page it opens to show one setting. */
export interface RevealSettingState {
  /** The setting's label, then those listed above it on the page, nearest first. */
  revealSetting: readonly string[];
}

export function revealSettingState(
  item: SettingsSearchItem,
  setting: SettingsSearchEntry | undefined,
): RevealSettingState | undefined {
  const position = setting ? (item.settings ?? []).indexOf(setting) : -1;
  if (position < 0) return undefined;
  const labels = item.settings!.slice(0, position + 1).map(({ label }) => label);
  return { revealSetting: labels.reverse() };
}

export function settingToReveal(state: unknown): readonly string[] | null {
  const labels = (state as Partial<RevealSettingState> | null)?.revealSetting;
  return Array.isArray(labels) && labels.length > 0 ? labels : null;
}

/** Bubbles from a revealed row, so a disclosure around it stays open and a hidden pane opens. */
export const SETTING_REVEALED_EVENT = "silo:setting-revealed";

/** How long a page gets to load the setting's row. */
const GIVE_UP_MS = 8000;
/** How long the row gets once the ones above it are there. */
const SETTLE_MS = 700;
const MARK_MS = 2500;
/** How long the row is kept in view while the page above it still loads. */
const FOLLOW_MS = 6000;
/** Closer to the edge than this, a row is hard to spot or under the phone header. */
const EDGE_PX = 96;
/** What a person does to take over the page. */
const TAKEOVER_EVENTS = ["wheel", "touchmove", "pointerdown", "keydown"] as const;

let searching = false;
const listeners = new Set<() => void>();

function setSearching(next: boolean) {
  if (searching === next) return;
  searching = next;
  for (const listener of listeners) listener();
}

/** Whether a row is being looked for; closed disclosures open meanwhile. */
export function isSearchingForSetting(): boolean {
  return searching;
}

export function subscribeSettingReveal(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

const normalize = (text: string | null) => (text ?? "").replace(/\s+/g, " ").trim();

/** The elements whose text is `label`, in page order: control labels, then headings, then any text. */
function* elementsNaming(root: Element, label: string): Generator<Element[]> {
  const wanted = normalize(label);
  for (const selector of ["label", "h2, h3, h4, legend"]) {
    yield [...root.querySelectorAll(selector)].filter(
      (element) => normalize(element.textContent) === wanted,
    );
  }
  const texts = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  const found: Element[] = [];
  for (let node = texts.nextNode(); node; node = texts.nextNode()) {
    const element = node.parentElement;
    if (
      element &&
      normalize(node.nodeValue) === wanted &&
      !element.closest('h1, nav, option, [data-slot="badge"], [data-setting-ignore]')
    ) {
      found.push(element);
    }
  }
  yield found;
}

/**
 * The element naming the first of `labels`. A page can use one name twice, more
 * often in translation: the second listed is then the second on the page.
 */
function findLabel(root: Element, [label, ...above]: readonly string[]): Element | undefined {
  if (label === undefined) return undefined;
  const earlier = above.filter((other) => other === label).length;
  for (const elements of elementsNaming(root, label)) {
    if (elements.length > earlier) return elements[earlier];
  }
  return undefined;
}

function showRow(label: Element, exact: boolean) {
  const row = label.closest<HTMLElement>("[data-setting-row]") ?? label.parentElement;
  if (!row) return;
  row.dispatchEvent(new Event(SETTING_REVEALED_EVENT, { bubbles: true }));
  // Next frame: sections opened only for the search close first, since one above
  // the row would move it, and a page can bring a hidden row into view.
  const frame = requestAnimationFrame(() => {
    // Focus goes along, so a screen reader reads the row and Tab reaches its control next.
    if (!row.hasAttribute("tabindex")) {
      row.tabIndex = -1;
      row.addEventListener("blur", () => row.removeAttribute("tabindex"), { once: true });
    }
    row.focus({ preventScroll: true });
    row.scrollIntoView?.({ block: "center", behavior: motionScrollBehavior() });
  });
  const stopFollowing = keepInView(row);
  const unmark = () => delete row.dataset.settingRevealed;
  if (exact) row.dataset.settingRevealed = "";
  const timer = exact ? window.setTimeout(unmark, MARK_MS) : undefined;
  return () => {
    cancelAnimationFrame(frame);
    stopFollowing?.();
    window.clearTimeout(timer);
    unmark();
  };
}

/** Scrolls back to `row` when a part of the page above it loads late and pushes it out of view. */
function keepInView(row: HTMLElement) {
  if (typeof ResizeObserver === "undefined") return;
  const observer = new ResizeObserver(() => {
    const { top, bottom } = row.getBoundingClientRect();
    if (top < EDGE_PX || bottom > window.innerHeight - EDGE_PX) {
      row.scrollIntoView({ block: "center" });
    }
  });
  const stop = () => {
    observer.disconnect();
    window.clearTimeout(timer);
    for (const type of TAKEOVER_EVENTS) window.removeEventListener(type, stop, true);
  };
  const timer = window.setTimeout(stop, FOLLOW_MS);
  // A late row can still be moving after the lookup deadline.
  for (const type of TAKEOVER_EVENTS) {
    window.addEventListener(type, stop, { capture: true, passive: true });
  }
  observer.observe(document.body);
  return stop;
}

/**
 * Shows the first of `labels` once `root` has it, or the nearest of the others
 * when it does not come. Stops looking when the person starts using the page.
 * Returns a function that stops it early.
 */
export function revealSetting(root: Element, labels: readonly string[]): () => void {
  let settleTimer: number | undefined;
  let shown: Element | undefined;
  let exact = false;
  let clearRow: (() => void) | undefined;

  function removeListeners() {
    for (const type of TAKEOVER_EVENTS) window.removeEventListener(type, stop, true);
  }
  function stop() {
    observer.disconnect();
    window.clearTimeout(giveUpTimer);
    window.clearTimeout(settleTimer);
    removeListeners();
    clearRow?.();
    setSearching(false);
  }
  function show(found: Element, isExact: boolean) {
    window.clearTimeout(settleTimer);
    clearRow?.();
    shown = found;
    exact = isExact;
    clearRow = showRow(found, exact);
    setSearching(false);
  }
  function showNearest() {
    for (let i = 0; i < labels.length; i += 1) {
      const found = findLabel(root, labels.slice(i));
      if (!found) continue;
      show(found, i === 0);
      return true;
    }
    return false;
  }
  function look() {
    // A capabilities response can add a missing row or move one out of
    // Advanced. Keep watching, but don't rescan while the exact row survives.
    if (shown && exact && root.contains(shown)) return true;
    const found = findLabel(root, labels);
    if (found) {
      show(found, true);
      return true;
    }
    if (shown) return true;
    // Headings can be there long before the settings under them have loaded.
    if (root.querySelector('[data-slot="skeleton"], [aria-busy="true"]')) {
      window.clearTimeout(settleTimer);
      settleTimer = undefined;
    } else if (
      settleTimer === undefined &&
      labels.some((_, i) => findLabel(root, labels.slice(i)))
    ) {
      settleTimer = window.setTimeout(showNearest, SETTLE_MS);
    }
    return false;
  }

  const observer = new MutationObserver(look);
  const giveUpTimer = window.setTimeout(() => {
    observer.disconnect();
    window.clearTimeout(settleTimer);
    // A final fallback still schedules a frame. Input must be able to
    // cancel it before it moves focus.
    requestAnimationFrame(removeListeners);
    if ((shown && root.contains(shown)) || showNearest()) return;
    setSearching(false);
    // The search dialog that had the focus is gone, so the page takes it.
    if (root instanceof HTMLElement && document.activeElement === document.body) {
      root.focus({ preventScroll: true });
    }
  }, GIVE_UP_MS);
  for (const type of TAKEOVER_EVENTS) {
    window.addEventListener(type, stop, { capture: true, passive: true });
  }
  observer.observe(root, {
    childList: true,
    subtree: true,
    characterData: true,
    attributeFilter: ["aria-busy"],
  });
  if (!look()) setSearching(true);
  return stop;
}
