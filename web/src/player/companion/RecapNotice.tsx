import { useT } from "@/i18n";

import { Notice } from "./Notice";
import type { RecapSection } from "./useWatchCompanion";

interface RecapNoticeProps {
  section: RecapSection;
  /** Which recap the section is: the wording differs. */
  kind: "previously" | "lastSeason";
  /** True once the server refused to write this recap: one it has not started then reads as failed. */
  refused?: boolean;
}

/**
 * What to tell the viewer about a recap that has no bullets to show. A failed
 * recap offers no retry: the server tries again on its own once its wait is up.
 */
export function RecapNotice({ section, kind, refused = false }: RecapNoticeProps) {
  const t = useT();
  const preparing = (
    <Notice busy>
      {kind === "previously"
        ? t("web.player.companion.state.preparingPreviously")
        : t("web.player.companion.state.preparingLastSeason")}
    </Notice>
  );
  switch (section.state) {
    case "ready":
      return null;
    case "preparing":
      return preparing;
    case "not_started":
      // It is being asked for, until the server says no.
      return refused ? <Notice>{t("web.player.companion.state.failed")}</Notice> : preparing;
    case "failed":
      return <Notice>{t("web.player.companion.state.failed")}</Notice>;
    case "off":
      return <Notice>{t("web.player.companion.state.off")}</Notice>;
    case "empty":
      if (section.reason === "not_a_premiere") {
        return <Notice>{t("web.player.companion.state.notAPremiere")}</Notice>;
      }
      return (
        <Notice>
          {kind === "previously"
            ? t("web.player.companion.state.nothingEarlier")
            : t("web.player.companion.state.noEarlierSeason")}
        </Notice>
      );
  }
}
