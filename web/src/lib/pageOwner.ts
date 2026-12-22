/**
 * Whose page an address is.
 *
 * An address can say what someone searched for, how they filtered a library or
 * which title they had open. So a page belongs to the person it was shown to,
 * one profile of one account, and only that person gets it back: after signing
 * in again, after "Who's watching?", on Back and Forward, and on a reload.
 * Anyone else starts on Home. An address nobody has been shown yet, such as a
 * link opened while signed out, belongs to whoever opens it.
 *
 * The owner is kept in the history entry's state, where a reload or a Back
 * still finds it. Where that can fail, the rule errs on the private side:
 * someone may lose their place, but nobody gets another person's.
 */
import type { Profile, User } from "@/api/types";
import { guardRedirectTarget, sanitizeAuthRedirect } from "@/lib/authRedirect";
import { historyEntryId } from "@/lib/scrollRestoration";

interface PageLocation {
  key: string;
  pathname: string;
  search: string;
  hash: string;
}

const STATE_KEY = "siloPageOwner";
/** sessionStorage: the last page shown in this tab, and whether a guard sent its owner away. */
const LAST_PAGE_KEY = "silo:last-page";
/** sessionStorage: owners the browser would not keep in the history, by entry. */
const UNMARKED_KEY = "silo:unmarked-pages";

/**
 * The person using the app, or null until a profile is chosen. An
 * administrator viewing as an account is not that account's own person.
 */
export function personId(
  user: Pick<User, "id" | "impersonation"> | null,
  profile: Pick<Profile, "id"> | null,
): string | null {
  if (!user || !profile) return null;
  return `${user.id}:${user.impersonation?.impersonator_user_id ?? 0}:${profile.id}`;
}

/**
 * Home, the picker and the settings pages have the same address for everyone,
 * so they have no owner. Settings > Profiles also switches the person in place.
 */
function hasOwner({ pathname, search }: PageLocation): boolean {
  if (pathname === "/" || pathname === "/profiles") return false;
  return search !== "" || !/^\/settings(\/|$)/.test(pathname);
}

function pageAddress({ pathname, search }: PageLocation): string {
  return `${pathname}${search}`;
}

function read(key: string): Record<string, unknown> {
  try {
    return (JSON.parse(window.sessionStorage.getItem(key) ?? "null") ?? {}) as Record<
      string,
      unknown
    >;
  } catch {
    return {};
  }
}

function write(key: string, value: Record<string, unknown>): void {
  try {
    window.sessionStorage.setItem(key, JSON.stringify(value));
  } catch {
    // Without storage people start on Home more often.
  }
}

/**
 * The history state of the entry `location` is, or null when the browser is on
 * another one: the router can be ahead of what is on screen.
 */
function entryState(location: PageLocation): Record<string, unknown> | null {
  const state = (window.history.state ?? {}) as Record<string, unknown>;
  return (state.key ?? "default") === location.key ? state : null;
}

/**
 * The owner of every entry this page load has met; null for an address nobody
 * was shown. The first answer stands until the page is shown to someone: a
 * guard asks again after its redirect has replaced the entry.
 */
const owners = new Map<string, string | null>();
/** Who is on a page right now; null on the sign-in pages and the picker. */
let viewer: string | null = null;

function pageOwner(location: PageLocation): string | null {
  if (!hasOwner(location)) return null;
  const entry = historyEntryId(location);
  const known = owners.get(entry);
  const state = entryState(location);
  // Skip links on one page all share an entry id, so there the entry comes first.
  if (known !== undefined && !(state && location.key === "default")) return known;
  // An address loaded again can come without its history, as when the session
  // ends during a reload. The last page shown here is still that person's.
  const last = read(LAST_PAGE_KEY);
  const owner =
    state?.[STATE_KEY] ??
    read(UNMARKED_KEY)[entry] ??
    (last.page === pageAddress(location) ? last.owner : known);
  const answer = typeof owner === "string" ? owner : null;
  owners.set(entry, answer);
  return answer;
}

/** Makes a page this person's, wherever the browser lets that be kept. */
function claimPage(location: PageLocation, person: string): void {
  if (!hasOwner(location)) return;
  const entry = historyEntryId(location);
  owners.set(entry, person);
  const state = entryState(location);
  if (state?.[STATE_KEY] === person) return;
  try {
    if (state) window.history.replaceState({ ...state, [STATE_KEY]: person }, "");
  } catch {
    // Safari throws after a burst of history writes. Chrome only ignores them.
  }
  if (entryState(location)?.[STATE_KEY] !== person) {
    write(UNMARKED_KEY, { ...read(UNMARKED_KEY), [entry]: person });
  }
}

export function belongsToSomeoneElse(location: PageLocation, person: string): boolean {
  const owner = pageOwner(location);
  return owner !== null && owner !== person;
}

/** Records that `person` is on this page. Returns the cleanup for when they leave it. */
export function showPage(location: PageLocation, person: string): () => void {
  viewer = person;
  claimPage(location, person);
  write(LAST_PAGE_KEY, { owner: person, page: pageAddress(location) });
  return () => {
    viewer = null;
  };
}

/**
 * Makes the entry just navigated to the viewer's. A page left before it loaded
 * is never shown, but it is in the history too. Returns false, changing
 * nothing, when the entry is someone else's.
 */
export function markEntry(location: PageLocation): boolean {
  if (viewer === null) return true;
  if (belongsToSomeoneElse(location, viewer)) return false;
  claimPage(location, viewer);
  return true;
}

/**
 * Where a guard sends someone who has to sign in or choose a profile first.
 * A page somebody was on is left out of the address, which the next person
 * sees and would be sent on to; `setPageAside` keeps it instead.
 */
export function leavePageTarget(base: string, location: PageLocation): string {
  return pageOwner(location) === null ? guardRedirectTarget(base, location) : base;
}

/** Keeps the page being left for the person who was on it. */
export function setPageAside(location: PageLocation): void {
  const owner = pageOwner(location);
  if (owner !== null) write(LAST_PAGE_KEY, { owner, page: pageAddress(location), left: true });
}

/** The page set aside for this person, or null. */
export function returnPage(person: string | null): string | null {
  const { owner, page, left } = read(LAST_PAGE_KEY);
  if (person === null || owner !== person || left !== true || typeof page !== "string") return null;
  return sanitizeAuthRedirect(page);
}

/** Test seam: this state outlives a render, so tests have to reset it. */
export function resetPageOwner(): void {
  owners.clear();
  viewer = null;
  window.sessionStorage.removeItem(LAST_PAGE_KEY);
  window.sessionStorage.removeItem(UNMARKED_KEY);
  window.history.replaceState(null, "");
}
