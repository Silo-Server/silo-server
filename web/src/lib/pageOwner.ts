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
 * still finds it.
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
const RETURN_PAGE_KEY = "silo:return-page";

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

function entryState(): Record<string, unknown> {
  return (window.history.state ?? {}) as Record<string, unknown>;
}

/**
 * The page last shown to someone. The router's history can be ahead of what is
 * on screen, so the current entry's state is not enough to tell.
 */
let shown: { entry: string; owner: string } | null = null;
/** Who is on a page right now; null on the sign-in pages and the picker. */
let viewer: string | null = null;

function pageOwner(location: PageLocation): string | null {
  if (!hasOwner(location)) return null;
  if (shown?.entry === historyEntryId(location)) return shown.owner;
  const state = entryState();
  if ((state.key ?? "default") !== location.key) return null;
  const owner = state[STATE_KEY];
  return typeof owner === "string" ? owner : null;
}

export function belongsToSomeoneElse(location: PageLocation, person: string): boolean {
  const owner = pageOwner(location);
  return owner !== null && owner !== person;
}

/** Records that `person` is on this page. Returns the cleanup for when they leave it. */
export function showPage(location: PageLocation, person: string): () => void {
  shown = { entry: historyEntryId(location), owner: person };
  viewer = person;
  markEntry();
  removeReturnPage();
  return () => {
    viewer = null;
  };
}

/**
 * Marks the current history entry as the viewer's. Run on every navigation as
 * well as on every page shown: a page left before it loaded is in the history
 * too.
 */
export function markEntry(): void {
  const state = entryState();
  if (viewer === null || STATE_KEY in state) return;
  try {
    window.history.replaceState({ ...state, [STATE_KEY]: viewer }, "");
  } catch {
    // Safari refuses a burst of history writes; the next one marks the entry.
  }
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
  if (owner === null) return;
  try {
    const page = `${location.pathname}${location.search}`;
    window.sessionStorage.setItem(RETURN_PAGE_KEY, JSON.stringify({ owner, page }));
  } catch {
    // Without storage they start on Home.
  }
}

/** The page set aside for this person, or null. */
export function returnPage(person: string | null): string | null {
  try {
    const saved = JSON.parse(window.sessionStorage.getItem(RETURN_PAGE_KEY) ?? "null") as {
      owner?: unknown;
      page?: unknown;
    } | null;
    if (person === null || saved?.owner !== person || typeof saved.page !== "string") return null;
    return sanitizeAuthRedirect(saved.page);
  } catch {
    return null;
  }
}

function removeReturnPage(): void {
  try {
    window.sessionStorage.removeItem(RETURN_PAGE_KEY);
  } catch {
    // Storage unavailable
  }
}

/** Test seam: module and history state outlive a render, so tests have to reset them. */
export function resetPageOwner(): void {
  shown = null;
  viewer = null;
  window.history.replaceState(null, "");
}
