import { useLayoutEffect, useState } from "react";
import type { SubtitlePane } from "@/lib/subtitlePosition";

const EMPTY: SubtitlePane = {
  width: 0,
  height: 0,
  safe: { top: 0, right: 0, bottom: 0, left: 0 },
};

/** An element's size, with its padding as the area that isn't safe to draw on. */
function measure(element: HTMLElement): SubtitlePane {
  const style = getComputedStyle(element);
  const px = (value: string) => parseFloat(value) || 0;
  return {
    width: element.clientWidth,
    height: element.clientHeight,
    safe: {
      top: px(style.paddingTop),
      right: px(style.paddingRight),
      bottom: px(style.paddingBottom),
      left: px(style.paddingLeft),
    },
  };
}

/** The area subtitles are laid out in, kept current; 0 by 0 until it is measured. */
export function useSubtitlePane(element: HTMLElement | null): SubtitlePane {
  const [pane, setPane] = useState(EMPTY);
  useLayoutEffect(() => {
    if (!element) return;
    const update = () => setPane(measure(element));
    update();
    if (typeof ResizeObserver === "undefined") return;
    // The content box shrinks with the padding, so a changed safe area counts.
    const observer = new ResizeObserver(update);
    observer.observe(element);
    return () => observer.disconnect();
  }, [element]);
  return pane;
}
