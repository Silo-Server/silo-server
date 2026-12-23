import type { MouseEvent } from "react";

import { leaveForProvider } from "@/lib/externalSignIn";

// eslint-disable-next-line no-control-regex -- the pattern matches control characters on purpose
const CONTROL_CHARACTER = /[\u0000-\u001f\u007f]/;

/**
 * The page to open after signing in or choosing a profile, or null when the
 * value could leave this site. Browsers read a backslash in the path as a
 * slash and drop tabs and newlines, so "/\evil.example" and "/\t/evil.example"
 * both resolve to another host. The query and fragment can't change the host.
 */
export function sanitizeAuthRedirect(value: string | null | undefined): string | null {
  if (!value) {
    return null;
  }
  if (!value.startsWith("/")) {
    return null;
  }
  if (value.startsWith("//")) {
    return null;
  }
  const path = value.split(/[?#]/, 1)[0] ?? "";
  if (path.includes("\\") || CONTROL_CHARACTER.test(path)) {
    return null;
  }
  return value;
}

/**
 * Builds a guard redirect target (e.g. "/login") that preserves the current
 * location so the user returns to it after authenticating or choosing a
 * profile.
 */
export function guardRedirectTarget(
  base: string,
  location: { pathname: string; search: string },
): string {
  const destination = `${location.pathname}${location.search}`;
  if (destination === "/" || destination === "") {
    return base;
  }
  return `${base}?redirect=${encodeURIComponent(destination)}`;
}

/**
 * Takes the redirect out of a sign-in or sign-up page's address as the person
 * goes on to a provider or to the other of the two pages, which carries it
 * from there. The page left stays in the history: the next person to go Back
 * to it would be sent on to the redirect. Returns false when the browser
 * refused, by throwing or silently, as it does after a burst of history
 * writes; then leave in place of this page.
 */
export function dropRedirectFromAddress(): boolean {
  const url = new URL(window.location.href);
  url.searchParams.delete("redirect");
  try {
    window.history.replaceState(window.history.state, "", url);
  } catch {
    // The address below tells.
  }
  return !new URLSearchParams(window.location.search).has("redirect");
}

/** For a link that leaves such a page. The person gets there either way. */
export function dropRedirectOnClick(event: MouseEvent<HTMLAnchorElement>): void {
  if (dropRedirectFromAddress()) return;
  event.preventDefault();
  leaveForProvider(event.currentTarget.href, { replace: true });
}
