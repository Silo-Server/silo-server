/**
 * Marks that a setup link was tapped while its code was about to expire, so
 * the code was replaced first. The next link that shows opens by itself.
 */
export const OPEN_AFTER_RENEW_KEY = "silo.setupLink.openAfterRenew";

/**
 * Whether a freshly shown setup link should open by itself: a tap asked for
 * it while the previous code was replaced, and this one has at least
 * minLifeMs left. The mark is used once.
 */
export function openLinkAfterRenew(expiresAt: number, minLifeMs: number): boolean {
  try {
    if (sessionStorage.getItem(OPEN_AFTER_RENEW_KEY) !== "1") return false;
    if (expiresAt - Date.now() < minLifeMs) return false;
    sessionStorage.removeItem(OPEN_AFTER_RENEW_KEY);
    return true;
  } catch {
    return false;
  }
}

/** Opens a setup link: on a phone or tablet with Silo, the Silo app. */
export function openSetupLink(link: string): void {
  window.location.assign(link);
}
