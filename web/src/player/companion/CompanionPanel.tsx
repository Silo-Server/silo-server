import { useEffect, useId, useRef, type KeyboardEvent } from "react";
import { X } from "lucide-react";

import { isRemoteBack } from "@/hooks/useRemoteBackKey";
import { useT } from "@/i18n";
import { readingArrowKey } from "@/lib/direction";
import { DIALOG } from "@/lib/spatialTargets";

import { COMPANION_PANEL_ID } from "./CompanionButton";
import { JustSaidTab } from "./JustSaidTab";
import { PreviouslyTab } from "./PreviouslyTab";
import { SoFarTab } from "./SoFarTab";
import type { SoFar } from "./useSoFar";
import type { JustSaidRead } from "./useWatchCompanion";

export type CompanionTab = "previously" | "soFar" | "justSaid";

const TABS = [
  { id: "previously", label: "web.player.companion.tabs.previously" },
  { id: "soFar", label: "web.player.companion.tabs.soFar" },
  { id: "justSaid", label: "web.player.companion.tabs.justSaid" },
] as const;

/** A player menu, mounted only while it is open; the touch sheet's parts carry the attribute. */
const PLAYER_MENU = '[role="menu"], [data-player-menu]';

/** What a Back key belongs to when it comes from inside it. */
const OVERLAY = `dialog, [role="dialog"], [role="alertdialog"], ${PLAYER_MENU}`;

/** What the recap tabs need from the player: where the Last season group stands. */
export interface CompanionRecapState {
  /** The playback attempt the viewer is playing in. */
  attemptId: string | null | undefined;
  lastSeasonOpen: boolean;
  onLastSeasonOpenChange: (open: boolean) => void;
  /** "So far" for the point the viewer last paused at. */
  soFar: SoFar;
  /** The playhead when the panel opened, in whole seconds. */
  openedAt: number;
  /** True while the file playing is one part of a film split across files. */
  splitFilm: boolean;
  /** True for a movie: it has no earlier episodes, so no "Previously on" tab. */
  movie: boolean;
  /** True once the server refused to write the "Previously on" recap for this attempt and file. */
  previouslyRefused: boolean;
  /** The same for last season's recap. */
  lastSeasonRefused: boolean;
  /** True the first time a request is named; see `useRequestRecord`. */
  claim: (request: string) => boolean;
}

interface CompanionPanelProps {
  open: boolean;
  tab: CompanionTab;
  onTabChange: (tab: CompanionTab) => void;
  onClose: () => void;
  /** What the Just said tab reads. */
  justSaid: JustSaidRead;
  /** False for a Watch Party guest, who cannot seek: lines are text only. */
  canReplay: boolean;
  onReplay: (seconds: number) => void;
  /** Null when the server writes no recaps (no text provider, or a granted app): only Just said shows. */
  recap: CompanionRecapState | null;
}

/**
 * The Watch Companion panel: a side panel from the `sm` width up, a bottom
 * sheet below it, and a full-height side drawer on a short landscape screen.
 * It stays mounted while closed, inert and invisible, so the button's
 * `aria-controls` has its target. Only an open panel is a dialog: it is what
 * keeps the player's keyboard shortcuts off its buttons, and a closed one in
 * the player would read as an open dialog or menu to it. Opening never changes
 * play state.
 */
export function CompanionPanel({
  open,
  tab,
  onTabChange,
  onClose,
  justSaid,
  canReplay,
  onReplay,
  recap,
}: CompanionPanelProps) {
  const t = useT();
  const idBase = useId();
  const panelRef = useRef<HTMLElement>(null);
  const tabRefs = useRef<Partial<Record<CompanionTab, HTMLButtonElement | null>>>({});
  // Without recaps there is one tab, and no tab bar to choose from.
  const tabs: readonly (typeof TABS)[number][] = TABS.filter((candidate) => {
    if (candidate.id === "justSaid") return true;
    return recap !== null && !(recap.movie && candidate.id === "previously");
  });
  const tabbed = tabs.length > 1;
  const activeTab = tabs.some((candidate) => candidate.id === tab) ? tab : "justSaid";

  // Opening moves focus into the panel, and a remote's Back, Escape among them,
  // closes it. Closing from the keyboard hands focus back to what opened it.
  useEffect(() => {
    const panel = panelRef.current;
    if (!open || !panel) return;
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    panel.focus({ preventScroll: true });
    let closedByKey = false;
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.defaultPrevented || !isRemoteBack(event)) return;
      // The player's own guards: a modified key is another shortcut, and Escape
      // in fullscreen is the browser leaving fullscreen.
      if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
      if (event.key === "Escape" && document.fullscreenElement) return;
      // A menu or a dialog over the player takes Back before the panel does,
      // an open player menu even when the focus is outside it.
      const overlay = event.target instanceof Element ? event.target.closest(OVERLAY) : null;
      if ((overlay && overlay !== panel) || document.querySelector(`${DIALOG}, ${PLAYER_MENU}`))
        return;
      event.preventDefault();
      closedByKey = true;
      onClose();
    };
    // In the capture phase, so that the player's own Back, which leaves the
    // player, finds the key claimed whichever listener was added first.
    document.addEventListener("keydown", onKeyDown, true);
    return () => {
      document.removeEventListener("keydown", onKeyDown, true);
      const active = document.activeElement;
      const focusWasInside = !active || active === document.body || panel.contains(active);
      if (!closedByKey && !focusWasInside) return;
      // The start chip and the pause card are gone once the panel is open: the
      // control-bar button stands in for them.
      const back =
        opener?.isConnected && opener !== document.body
          ? opener
          : document.querySelector<HTMLElement>(`[aria-controls="${COMPANION_PANEL_ID}"]`);
      back?.focus({ preventScroll: true });
    };
  }, [open, onClose]);

  const onTabKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    const key = readingArrowKey({ key: event.key, currentTarget: event.currentTarget });
    const index = tabs.findIndex((candidate) => candidate.id === activeTab);
    let next: number;
    if (key === "ArrowRight") next = (index + 1) % tabs.length;
    else if (key === "ArrowLeft") next = (index + tabs.length - 1) % tabs.length;
    else if (key === "Home") next = 0;
    else if (key === "End") next = tabs.length - 1;
    else return;
    event.preventDefault();
    const target = tabs[next]!.id;
    onTabChange(target);
    tabRefs.current[target]?.focus();
  };

  const activeLabel = tabs.find((candidate) => candidate.id === activeTab)!.label;

  return (
    <aside
      ref={panelRef}
      id={COMPANION_PANEL_ID}
      role={open ? "dialog" : undefined}
      aria-label={t("web.player.companion.title")}
      tabIndex={-1}
      inert={!open}
      className={`hud-panel hud-drawer absolute inset-x-0 bottom-0 z-30 h-[min(29.375rem,75dvh)] max-w-none rounded-t-[1.25rem] rounded-b-none pb-[max(0.5rem,env(safe-area-inset-bottom))] outline-none sm:inset-x-auto sm:end-3 sm:top-[4.5rem] sm:bottom-[max(6rem,var(--player-dock-clearance,0px))] sm:h-auto sm:w-[23.25rem] sm:rounded-2xl sm:pb-1.5 ${
        open ? "" : "pointer-events-none invisible"
      }`}
    >
      {open ? (
        <>
          <span aria-hidden="true" className="hud-sheet-handle sm:hidden" />
          <div className="hud-panel-header shrink-0">
            <h2>{t(activeLabel)}</h2>
            <button
              type="button"
              className="hud-icon-btn -me-2"
              aria-label={t("web.ui.close")}
              onClick={onClose}
            >
              <X />
            </button>
          </div>
          <div
            role={tabbed ? "tabpanel" : undefined}
            id={`${idBase}-panel`}
            aria-labelledby={tabbed ? `${idBase}-${activeTab}` : undefined}
            className="flex min-h-0 flex-1 flex-col"
          >
            {activeTab === "justSaid" ? (
              <JustSaidTab read={justSaid} canReplay={canReplay} onReplay={onReplay} />
            ) : null}
            {activeTab === "soFar" && recap ? (
              <SoFarTab
                contentId={justSaid.contentId}
                fileId={justSaid.fileId}
                soFar={recap.soFar}
                openedAt={recap.openedAt}
                splitFilm={recap.splitFilm}
                canSeek={canReplay}
                onSeek={onReplay}
              />
            ) : null}
            {activeTab === "previously" && recap ? (
              <PreviouslyTab
                contentId={justSaid.contentId}
                fileId={justSaid.fileId}
                attemptId={recap.attemptId}
                previouslyRefused={recap.previouslyRefused}
                lastSeasonRefused={recap.lastSeasonRefused}
                claim={recap.claim}
                lastSeasonOpen={recap.lastSeasonOpen}
                onLastSeasonOpenChange={recap.onLastSeasonOpenChange}
              />
            ) : null}
          </div>
          {tabbed ? (
            <div
              role="tablist"
              aria-label={t("web.player.companion.tabs.label")}
              onKeyDown={onTabKeyDown}
              className={`mx-3 mt-2 mb-1 grid shrink-0 rounded-full bg-white/10 p-1 ${
                tabs.length === 2 ? "grid-cols-2" : "grid-cols-3"
              }`}
            >
              {tabs.map(({ id, label }) => {
                const selected = id === activeTab;
                return (
                  <button
                    key={id}
                    ref={(element) => {
                      tabRefs.current[id] = element;
                    }}
                    type="button"
                    role="tab"
                    id={`${idBase}-${id}`}
                    aria-selected={selected}
                    aria-controls={`${idBase}-panel`}
                    tabIndex={selected ? 0 : -1}
                    className={`rounded-full p-2 text-[0.8125rem] font-semibold transition-colors ${
                      selected
                        ? "bg-[var(--hud-paper)] text-black"
                        : "text-[var(--hud-paper)] hover:bg-white/10"
                    }`}
                    onClick={() => onTabChange(id)}
                  >
                    {t(label)}
                  </button>
                );
              })}
            </div>
          ) : null}
        </>
      ) : null}
    </aside>
  );
}
