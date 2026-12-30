import type { MessageKey } from "@/i18n";
import { isLoopbackURL } from "@/pages/settings/connectApps";

/**
 * Project the bridge's redisplayable callback onto the accepted v2 delivery
 * route. Keep the configured host, deployment prefix and existing token.
 * This changes only the displayed/copied URL, never provider configuration.
 */
function resolveWebhookURL(value: string, origin: string) {
  // Settings can contain an address the browser rejects, e.g. port 99999.
  // Recover only the known delivery path, never a second host from the input.
  if (!URL.canParse(value, origin)) {
    const path = value.match(/\/api\/v[12]\/autoscan\/webhooks\/[\w-]+$/);
    if (path) value = path[0];
  }
  const url = new URL(value, origin);
  url.pathname = url.pathname.replace(
    /\/api\/v1\/autoscan\/webhooks\/([^/]+)$/,
    "/api/v2/autoscan/webhooks/$1",
  );
  return { url: url.toString(), usesBrowserAddress: value.startsWith("/") };
}

export function autoscanWebhookURL(value: string, origin: string): string {
  return resolveWebhookURL(value, origin).url;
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
  const resolved = resolveWebhookURL(url, origin);
  if (isLoopbackURL(resolved.url)) return "web.admin.autoscan.webhook.address.localhost";
  return resolved.usesBrowserAddress ? "web.admin.autoscan.webhook.address.browser" : null;
}

/** Resolve a possibly relative webhook_url against the admin UI's own origin. */
export function absoluteWebhookURL(url: string): string {
  return autoscanWebhookURL(url, window.location.origin);
}
