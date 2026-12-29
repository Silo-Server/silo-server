import type { Translate } from "@/i18n";

import type { RecapSection } from "./useWatchCompanion";

/**
 * True while the recap is being written. One not started counts: it is being
 * asked for, until the server says no (`refused`).
 */
export function recapWaiting(section: RecapSection, refused = false): boolean {
  return section.state === "preparing" || (section.state === "not_started" && !refused);
}

/**
 * What to tell the viewer about a recap that has no bullets to show and is not
 * being written; null for one that is ready or on its way. A failed recap offers
 * no retry: the server tries again on its own once its wait is up. `kind` is
 * which recap the section is, since the wording differs.
 */
export function recapNotice(
  t: Translate,
  section: RecapSection,
  kind: "previously" | "lastSeason",
  refused = false,
): string | null {
  if (recapWaiting(section, refused)) return null;
  switch (section.state) {
    case "ready":
    case "preparing":
      return null;
    // Refused, or it would be waiting.
    case "not_started":
    case "failed":
      return t("web.player.companion.state.failed");
    case "off":
      return t("web.player.companion.state.off");
    case "empty":
      if (section.reason === "not_a_premiere") {
        return t("web.player.companion.state.notAPremiere");
      }
      return kind === "previously"
        ? t("web.player.companion.state.nothingEarlier")
        : t("web.player.companion.state.noEarlierSeason");
  }
}
