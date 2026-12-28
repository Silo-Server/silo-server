import type { PublicUrlStatus } from "@/hooks/queries/admin/publicUrl";
import type { MessageKey } from "@/i18n";

export const URL_KEY = "server.public_url";
export const CONFIRMED_KEY = "server.public_url_private_confirmed";

/** The settings PublicUrlFields edits, for the page's form. */
export const PUBLIC_URL_KEYS = [URL_KEY, CONFIRMED_KEY];

/** The warning for a public URL some people can't open, or undefined without one. */
export function publicUrlWarning(
  status: Pick<PublicUrlStatus, "reach" | "confirmed" | "links_available">,
): MessageKey | undefined {
  switch (status.reach) {
    case "unusable":
      return "web.admin.settings.publicUrl.unusable";
    case "this_machine":
      return "web.admin.settings.publicUrl.thisMachine";
    case "private":
      if (status.confirmed) return undefined;
      return status.links_available
        ? "web.admin.settings.publicUrl.private"
        : "web.admin.settings.publicUrl.privateHeld";
    default:
      return undefined;
  }
}
