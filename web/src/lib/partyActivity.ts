import type { Translate } from "@/i18n";
import type { PartyActivity } from "./watchTogether";
import { formatTime } from "@/player/utils/formatTime";

export function partyActivityText(event: PartyActivity, t: Translate) {
  const name = event.actor_name;
  switch (event.action) {
    case "joined":
      return t("watchParty.activity.joined", { name });
    case "left":
      return t("watchParty.activity.left", { name });
    case "play":
      return t("watchParty.activity.play", { name });
    case "pause":
      return t("watchParty.activity.pause", { name });
    case "seek":
      return t("watchParty.activity.seek", { name, time: formatTime(event.position_seconds ?? 0) });
    case "skip_intro":
      return t("watchParty.activity.skipIntro", { name });
    case "skip_recap":
      return t("watchParty.activity.skipRecap", { name });
  }
}
