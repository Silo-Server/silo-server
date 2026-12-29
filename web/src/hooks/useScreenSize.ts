import { useMemo, useSyncExternalStore } from "react";

function subscribe(listener: () => void) {
  window.addEventListener("resize", listener);
  return () => window.removeEventListener("resize", listener);
}

/** "390x844", turned the way the screen is held: iOS always reports it upright. */
function readScreen(): string {
  const { width, height } = window.screen;
  const turned = height > width && window.innerWidth > Math.max(width, window.innerHeight);
  return turned ? `${height}x${width}` : `${width}x${height}`;
}

/** This screen's size in px, which is what a fullscreen player fills. */
export function useScreenSize(): { width: number; height: number } {
  const size = useSyncExternalStore(subscribe, readScreen);
  return useMemo(() => {
    const [width = 0, height = 0] = size.split("x").map(Number);
    return { width, height };
  }, [size]);
}
