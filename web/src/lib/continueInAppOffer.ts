import { isHandheldDevice } from "@/lib/handheld";

/** Marks a phone or tablet that just created an account or accepted an invitation. */
export const CONTINUE_IN_APP_OFFER_KEY = "silo.continueInApp.offer";

/**
 * Notes, on a phone or tablet only, that the person just created an account
 * or accepted an invitation, so the next Home offers "Continue in the Silo
 * App". A computer gets nothing: the Set up a phone or tablet panel is there.
 */
export function offerContinueInApp(): void {
  if (!isHandheldDevice()) return;
  try {
    sessionStorage.setItem(CONTINUE_IN_APP_OFFER_KEY, "1");
  } catch {
    // No storage: no offer.
  }
}

/** Whether the offer is waiting. */
export function continueInAppOffered(): boolean {
  try {
    return sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY) === "1";
  } catch {
    return false;
  }
}

/** Ends the offer, whatever the person chose. */
export function endContinueInAppOffer(): void {
  try {
    sessionStorage.removeItem(CONTINUE_IN_APP_OFFER_KEY);
  } catch {
    // Nothing to end.
  }
}
