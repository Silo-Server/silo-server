import { ChevronDown, ChevronUp, ListVideo, Rows3, X } from "lucide-react";
import "@/styles/player-hud.css";
import { useLayoutEffect, useRef } from "react";
import { useT } from "@/i18n";
import { focusIsByKeyboard } from "@/lib/keyboardFocus";

interface ChannelActionsProps {
  onGuide?: () => void;
  onDown?: () => void;
  onUp?: () => void;
  onChannels?: () => void;
  listOpen?: boolean;
}

// The bar goes with the body it stands in (the player, the cover of a channel
// being tuned), and the next body brings one of its own. An action that had
// focus by keyboard as its bar went is kept here until the next bar gives it
// back, or the viewer turns to something else.
let carried: string | undefined;
const letGo = () => {
  carried = undefined;
  document.removeEventListener("pointerdown", letGo, true);
  document.removeEventListener("focusin", letGo, true);
};

function useCarriedFocus() {
  const bar = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const actions = bar.current;
    actions?.querySelector<HTMLElement>(`[data-action="${carried}"]`)?.focus();
    return () => {
      const focused = document.activeElement;
      const isOurs = focused instanceof HTMLElement && actions?.contains(focused);
      if (!isOurs || !focusIsByKeyboard()) return;
      carried = focused.dataset.action;
      document.addEventListener("pointerdown", letGo, true);
      document.addEventListener("focusin", letGo, true);
    };
  }, []);
  return bar;
}

/** The same actions stay under the pointer, and keep focus, while tuning and during playback. */
export function ChannelActions({
  onGuide,
  onDown,
  onUp,
  onChannels,
  listOpen,
}: ChannelActionsProps) {
  const t = useT();
  const bar = useCarriedFocus();
  return (
    <div ref={bar} className="contents">
      {onDown || listOpen !== undefined ? (
        <button
          type="button"
          className="hud-icon-btn"
          data-action="down"
          onClick={onDown}
          aria-disabled={!onDown}
          aria-label={t("web.tv.player.channelDown")}
          title={t("web.tv.player.channelDown")}
        >
          <ChevronDown aria-hidden="true" />
        </button>
      ) : null}
      {onUp || listOpen !== undefined ? (
        <button
          type="button"
          className="hud-icon-btn"
          data-action="up"
          onClick={onUp}
          aria-disabled={!onUp}
          aria-label={t("web.tv.player.channelUp")}
          title={t("web.tv.player.channelUp")}
        >
          <ChevronUp aria-hidden="true" />
        </button>
      ) : null}
      {onGuide ? (
        <button
          type="button"
          className="hud-icon-btn hud-channel-action"
          data-action="guide"
          title={t("web.tv.view.fullGuide")}
          onClick={(event) => {
            event.currentTarget.focus();
            onGuide();
          }}
        >
          <Rows3 aria-hidden="true" />
          <span className="max-md:sr-only">{t("web.tv.view.fullGuide")}</span>
        </button>
      ) : null}
      {onChannels ? (
        <button
          type="button"
          className="hud-icon-btn hud-channel-action"
          aria-expanded={listOpen}
          aria-haspopup="dialog"
          data-action="channels"
          title={t("web.tv.player.channels")}
          onClick={(event) => {
            event.currentTarget.focus();
            onChannels();
          }}
        >
          <ListVideo aria-hidden="true" />
          <span className="max-md:sr-only">{t("web.tv.player.channels")}</span>
        </button>
      ) : null}
    </div>
  );
}

export function ChannelBar({ onExit, ...props }: ChannelActionsProps & { onExit: () => void }) {
  const t = useT();
  return (
    <div className="hud-channel-overlay pointer-events-none absolute inset-0 z-50">
      <button
        type="button"
        className="hud-glass-btn hud-channel-exit pointer-events-auto absolute start-[max(1rem,env(safe-area-inset-left))] top-[max(1rem,env(safe-area-inset-top))] sm:start-[max(2rem,env(safe-area-inset-left))] sm:top-[max(1.5rem,env(safe-area-inset-top))]"
        onClick={onExit}
        title={t("web.player.exit")}
      >
        <X aria-hidden="true" />
        <span className="max-md:sr-only">{t("web.player.exit")}</span>
      </button>
      <div className="hud-card pointer-events-auto absolute end-[max(0.75rem,env(safe-area-inset-right))] top-[max(1rem,env(safe-area-inset-top))] flex items-center gap-0.5 p-1 sm:end-[max(2rem,env(safe-area-inset-right))] sm:top-[max(1.5rem,env(safe-area-inset-top))] sm:gap-1">
        <ChannelActions {...props} />
      </div>
    </div>
  );
}
