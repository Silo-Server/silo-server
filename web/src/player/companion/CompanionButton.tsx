import { MessageSquareText } from "lucide-react";

import { useT } from "@/i18n";

/** The id of the panel this button opens. */
export const COMPANION_PANEL_ID = "watch-companion-panel";

/** The control-bar button that opens the companion panel. */
export function CompanionButton({ open, onClick }: { open: boolean; onClick: () => void }) {
  const t = useT();
  return (
    <button
      type="button"
      className="hud-icon-btn"
      aria-label={t("web.player.companion.openButton")}
      title={t("web.player.companion.title")}
      aria-expanded={open}
      aria-controls={COMPANION_PANEL_ID}
      aria-haspopup="dialog"
      onClick={onClick}
    >
      <MessageSquareText />
    </button>
  );
}
