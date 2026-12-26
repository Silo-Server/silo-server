import { useEffect, useState, type RefObject } from "react";

/**
 * How far the dock's top sits above the player's bottom edge, measured so
 * bottom-anchored subtitles, the skip pill and the next-episode card can
 * clear the controls while they show. It is the bar's height when the dock
 * sits at the bottom; on a phone held upright the dock sits under the
 * picture, and they must clear all of it. The .player-hud element is laid
 * out even while the controls are faded out, so it is readable regardless.
 *
 * `layoutKey` names what moves the upright-phone dock without necessarily
 * resizing anything the observer watches, such as the picture's shape and fit
 * (Fill has no such dock), so a change measures again.
 */
export function useDockClearance(
  containerRef: RefObject<HTMLElement | null>,
  enabled: boolean,
  layoutKey: string,
): number {
  const [dockClearance, setDockClearance] = useState(0);
  useEffect(() => {
    const container = containerRef.current;
    if (!container || !enabled) return;
    const hud = container.querySelector<HTMLElement>(".player-hud");
    if (!hud) return;
    const update = () => {
      // Layout offsets, not client rects: the hidden HUD is translated. Its
      // offset parent is the controls surface, which fills the player.
      const surface = hud.offsetParent as HTMLElement | null;
      setDockClearance(
        surface
          ? Math.max(hud.offsetHeight, surface.clientHeight - hud.offsetTop)
          : hud.offsetHeight,
      );
    };
    update();
    const ro = new ResizeObserver(update);
    ro.observe(hud);
    ro.observe(container);
    return () => ro.disconnect();
  }, [containerRef, enabled, layoutKey]);
  return dockClearance;
}
