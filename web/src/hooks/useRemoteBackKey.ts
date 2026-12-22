import { useEffect } from "react";

import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { hasEarlierEntry } from "@/lib/navigationHistory";
import { DIALOG } from "@/lib/spatialNavigation";

// Remotes send Back as Escape, Backspace, or GoBack depending on the remote
// and the browser. BrowserBack is left out: the browser already goes back on it.
export const REMOTE_BACK_KEYS = new Set(["Escape", "Backspace", "GoBack"]);

/**
 * Whether a keydown is a remote's Back for a surface that dismisses on it.
 * Escape always is; Backspace and GoBack typed into a field edit the field.
 */
export function isRemoteBack(event: KeyboardEvent): boolean {
  if (!REMOTE_BACK_KEYS.has(event.key)) return false;
  if (event.key === "Escape") return true;
  const target = event.target;
  return !(
    target instanceof HTMLInputElement ||
    target instanceof HTMLTextAreaElement ||
    (target instanceof HTMLElement && target.isContentEditable)
  );
}

const FIELD = "input, textarea, select";
const OVERLAY = 'dialog, [role="dialog"], [role="alertdialog"], [role="menu"], [role="listbox"]';

/**
 * Steps back one page when a remote's Back key reaches the page unclaimed.
 *
 * Listens on window, so dialogs, menus, popovers and the player, which all
 * listen lower down, close or claim Back first; any of them that handles the
 * key prevents its default and this leaves it alone. A key typed into a field
 * belongs to the field, and with no in-app page behind there is nothing to do.
 * Overlays close on Escape only, so the other Back keys reach them as Escape.
 *
 * With `enabled` false, Back still closes overlays but never leaves the page:
 * some pages hold unsaved edits that a stray Backspace or Escape would discard.
 */
export function useRemoteBackKey(enabled: boolean) {
  const navigate = useViewTransitionNavigate();

  useEffect(() => {
    // Leaving the player puts the title's page in the history a second time.
    // A step that lands on the same address looks like a dead key, so take
    // another.
    const goBack = () => {
      const from = window.location.href;
      window.addEventListener(
        "popstate",
        () => {
          if (window.location.href === from && hasEarlierEntry()) goBack();
        },
        { once: true },
      );
      navigate(-1);
    };
    // Escape during a mouse drag cancels the drag, which does not claim it.
    let pointerHeld = false;
    const onPointer = (event: PointerEvent) => {
      pointerHeld = event.type === "pointerdown";
    };
    const onKeyDown = (event: KeyboardEvent) => {
      // A held Back key repeats; one press is one page.
      if (!REMOTE_BACK_KEYS.has(event.key) || event.defaultPrevented || event.repeat) return;
      if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
      // Escape in fullscreen is the browser leaving fullscreen.
      if (event.key === "Escape" && document.fullscreenElement) return;
      const target = event.target instanceof Element ? event.target : null;
      if (target instanceof HTMLElement && target.isContentEditable) return;
      if (target?.closest(FIELD) || pointerHeld) return;
      if (target?.closest(OVERLAY) || document.querySelector(DIALOG)) {
        if (event.key === "Escape") return;
        event.preventDefault();
        (target ?? document).dispatchEvent(
          new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
        );
        return;
      }
      if (!enabled || !hasEarlierEntry()) return;
      event.preventDefault();
      goBack();
    };
    const pointerEvents = ["pointerdown", "pointerup", "pointercancel"] as const;
    window.addEventListener("keydown", onKeyDown);
    for (const type of pointerEvents) window.addEventListener(type, onPointer, true);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      for (const type of pointerEvents) window.removeEventListener(type, onPointer, true);
    };
  }, [enabled, navigate]);
}
