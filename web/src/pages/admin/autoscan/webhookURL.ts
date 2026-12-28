import type { MessageKey } from "@/i18n";
import { isLoopbackURL } from "@/pages/settings/connectApps";

/**
 * Project the bridge's redisplayable callback onto the accepted v2 delivery
 * route. Keep the configured host, deployment prefix and existing token.
 * This changes only the displayed/copied URL, never provider configuration.
 */
export function autoscanWebhookURL(value: string, origin: string): string {
  const url = new URL(value, origin);
  url.pathname = url.pathname.replace(
    /\/api\/v1\/autoscan\/webhooks\/([^/]+)$/,
    "/api/v2/autoscan/webhooks/$1",
  );
  return url.toString();
}

/**
 * A warning about the address a webhook URL uses, or null when it is one an
 * administrator configured. The server sends a bare path when it has neither a
 * public URL nor a local network address, so the browser's own address fills
 * in, and that may not be one Sonarr or Radarr can open.
 */
export function webhookAddressWarning(
  url: string,
  origin = window.location.origin,
): MessageKey | null {
  if (isLoopbackURL(autoscanWebhookURL(url, origin)))
    return "web.admin.autoscan.webhook.address.localhost";
  return url.startsWith("/") ? "web.admin.autoscan.webhook.address.browser" : null;
}

/** Resolve a possibly relative webhook_url against the admin UI's own origin. */
export function absoluteWebhookURL(url: string): string {
  return autoscanWebhookURL(url, window.location.origin);
}
