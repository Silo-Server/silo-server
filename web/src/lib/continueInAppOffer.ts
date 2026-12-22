import { useSyncExternalStore } from "react";
import { captureSessionIdentity } from "@/api/client";
import { isHandheldDevice } from "@/lib/handheld";

/**
 * Marks a phone or tablet that just created an account or accepted an
 * invitation: the account and the server it was on, as JSON.
 */
export const CONTINUE_IN_APP_OFFER_KEY = "silo.continueInApp.offer";

type StoredOffer = { user: number; server: string };

function readRaw(): string | null {
  try {
    return sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY);
  } catch {
    return null;
  }
}

function parse(raw: string | null): StoredOffer | null {
  if (!raw) return null;
  try {
    const value: unknown = JSON.parse(raw);
    if (
      typeof value === "object" &&
      value !== null &&
      typeof (value as StoredOffer).user === "number" &&
      typeof (value as StoredOffer).server === "string"
    ) {
      return value as StoredOffer;
    }
  } catch {
    // Not an offer this release wrote.
  }
  return null;
}

/** Whether a stored offer is for userId on the server this tab talks to. */
function offerFor(raw: string | null, userId: number | undefined): boolean {
  const offer = parse(raw);
  return (
    offer !== null &&
    userId !== undefined &&
    offer.user === userId &&
    offer.server === captureSessionIdentity().serverOrigin
  );
}

const listeners = new Set<() => void>();

function changed() {
  listeners.forEach((listener) => listener());
}

/**
 * Notes, on a phone or tablet only, that userId just created an account or
 * accepted an invitation on this server, so the next Home offers "Continue in
 * the Silo App" to that account. A computer gets nothing: the Set up a phone
 * or tablet panel is there.
 */
export function offerContinueInApp(userId: number): void {
  if (!isHandheldDevice()) return;
  try {
    sessionStorage.setItem(
      CONTINUE_IN_APP_OFFER_KEY,
      JSON.stringify({ user: userId, server: captureSessionIdentity().serverOrigin }),
    );
  } catch {
    // No storage: no offer.
  }
  changed();
}

/** Whether the offer waits for userId on this server. */
export function continueInAppOffered(userId: number | undefined): boolean {
  return offerFor(readRaw(), userId);
}

/**
 * Ends the offer, whatever the person chose. Signing out ends it too, so a
 * later sign-in in the same tab, by anyone, isn't offered it.
 */
export function endContinueInAppOffer(): void {
  try {
    sessionStorage.removeItem(CONTINUE_IN_APP_OFFER_KEY);
  } catch {
    // Nothing to end.
  }
  changed();
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/**
 * The offer as Home sees it for userId: offered when it waits for that
 * account on this server, stale when one is stored for anyone else (Home
 * drops it). Updated when the offer starts or ends. The first-run tour
 * waits while it is offered, so the two never open at once.
 */
export function useContinueInAppOffer(userId: number | undefined): {
  offered: boolean;
  stale: boolean;
} {
  const raw = useSyncExternalStore(subscribe, readRaw, () => null);
  const offered = offerFor(raw, userId);
  return { offered, stale: raw !== null && userId !== undefined && !offered };
}
