import { useEffect, type RefObject } from "react";

import { RULER_HEIGHT } from "@/components/tv/GuideRuler";

/**
 * While the guide is docked beside the picture, Page Up, Page Down and the
 * digits are its keys wherever focus is, not the player's: the first two
 * scroll its grid a page, and a digit starts a search, which finds a channel
 * by its number. Inside the grid Page Up and Down move the focused row, and
 * On Now has no grid: it scrolls with the page.
 */
export function useDockedGuideKeys(dockRef: RefObject<HTMLElement | null>, docked: boolean) {
  useEffect(() => {
    if (!docked) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      const dock = dockRef.current;
      const target = event.target as HTMLElement;
      // A dialog the guide opened stands outside the dock, and has its own keys.
      if (!dock || (target !== document.body && !dock.contains(target))) return;
      if (target.closest('input, textarea, select, [contenteditable], [role="menu"]')) return;
      if (/^[0-9]$/.test(event.key)) {
        // The digit itself is typed into the field that has focus by then.
        const search = dock.querySelector<HTMLInputElement>('input[type="search"]');
        search?.focus();
        search?.select();
        return;
      }
      if (event.key !== "PageUp" && event.key !== "PageDown") return;
      const grid = dock.querySelector<HTMLElement>('[role="grid"]');
      if (!grid || grid.contains(target)) return;
      event.preventDefault();
      const page = grid.clientHeight - RULER_HEIGHT;
      grid.scrollTop += event.key === "PageDown" ? page : -page;
    };
    // After the page's own handlers, which may have taken the key.
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [docked, dockRef]);
}
