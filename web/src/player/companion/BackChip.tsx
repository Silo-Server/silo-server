import { ArrowLeft, X } from "lucide-react";

import { codeNumber, useT } from "@/i18n";
import type { WatchPlaybackStartInput } from "@/pages/watchRouteHelpers";

import type { PlayerReturnTarget } from "../types";
import { formatTime } from "../utils/formatTime";

interface BackChipProps {
  target: PlayerReturnTarget;
  /** Starts another file in place of the one playing. */
  onStart: (start: WatchPlaybackStartInput) => void;
  onDismiss: () => void;
}

/**
 * The way back from a line an Ask answer cited, to the file and moment the question was asked at.
 * It sits in the player's top bar; player-hud.css places it and hides what it stands in for.
 */
export function BackChip({ target, onStart, onDismiss }: BackChipProps) {
  const t = useT();
  const time = formatTime(target.seconds);
  const label =
    "part" in target
      ? t("web.player.companion.backChip.part", { part: target.part, time })
      : t("web.player.companion.backChip.episode", {
          season: codeNumber(target.season),
          episode: codeNumber(target.episode),
          time,
        });

  return (
    <div className="hud-glass-btn hud-back-chip">
      <button
        type="button"
        className="hud-back-chip-go"
        onClick={() =>
          onStart({
            contentId: target.contentId,
            fileId: target.fileId,
            versionPicked: true,
            startSeconds: target.seconds,
            // The viewer was watching this moment: a recap or intro holding it is not skipped.
            lineSeconds: target.seconds,
          })
        }
      >
        <ArrowLeft aria-hidden="true" className="rtl:rotate-180" />
        <span>{label}</span>
      </button>
      <button
        type="button"
        className="hud-back-chip-x"
        aria-label={t("web.player.companion.backChip.dismiss")}
        onClick={onDismiss}
      >
        <X aria-hidden="true" />
      </button>
    </div>
  );
}
