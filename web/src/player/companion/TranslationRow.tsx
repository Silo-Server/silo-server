import { useT } from "@/i18n";

import { getLanguageName } from "../utils/languageNames";
import type { RecapSection } from "./useWatchCompanion";

interface TranslationRowProps {
  /** The section as the read shows it translated: its language and how its translation stands. */
  section: Pick<RecapSection, "language" | "translation"> | undefined;
  /** True once the viewer asked for the recap as written. */
  asked: boolean;
  onAsk: (asked: boolean) => void;
  /** True once the original read holds this section: the surface then shows it in place of the translation. */
  arrived: boolean;
  /** The read of the originals. */
  read: { isError: boolean; refetch: () => unknown };
}

/**
 * What a recap says about its translation, at the foot of its tab: that it is
 * translated and from which language, with a tap between the translation and
 * the original, so a poor translation cannot hide what the recap said. While
 * the translation is being written, or failed, the text is the original and
 * the row says so.
 *
 * The row describes the text on screen: it stays the translation's until the
 * original arrives, and says when the original could not be loaded. Another
 * tap then reads it again.
 */
export function TranslationRow({ section, asked, onAsk, arrived, read }: TranslationRowProps) {
  const t = useT();
  const translation = section?.translation;
  if (!translation) return null;

  if (translation.state === "preparing") {
    return (
      <p role="status" aria-busy="true" className="hud-item-secondary pb-1">
        {t("web.player.companion.translation.translating")}
      </p>
    );
  }
  if (translation.state === "failed") {
    return (
      <p role="status" className="hud-item-secondary pb-1">
        {t("web.player.companion.translation.failed")}
      </p>
    );
  }
  if (translation.state !== "ready" || !section?.language) return null;

  const showingOriginal = asked && arrived;
  const toggle = () => {
    onAsk(!showingOriginal);
    if (!showingOriginal && read.isError) void read.refetch();
  };
  return (
    <>
      <div className="hud-item-secondary flex items-center justify-between gap-3 pb-1">
        {showingOriginal ? null : (
          <span>
            {t("web.player.companion.translation.from", {
              language: getLanguageName(section.language),
            })}
          </span>
        )}
        <button type="button" className="ms-auto min-h-6 underline" onClick={toggle}>
          {showingOriginal
            ? t("web.player.companion.translation.showTranslation")
            : t("web.player.companion.translation.showOriginal")}
        </button>
      </div>
      {asked && !showingOriginal && read.isError ? (
        <p role="status" className="hud-item-secondary pb-1">
          {t("web.player.companion.translation.originalFailed")}
        </p>
      ) : null}
    </>
  );
}
