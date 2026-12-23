import { useEffect, type RefObject } from "react";

const RATIO_PROPERTY = "--main-content-ratio";

// Older browsers and TypeScript's older DOM types lack this property.
type TransitionDocument = Document & { readonly activeViewTransition?: ViewTransition | null };

/**
 * Keeps the incoming `main-content` view-transition snapshot at the live
 * page's proportions.
 *
 * Firefox paints that snapshot live but keeps the aspect ratio it had when it
 * was captured. A page whose sections load during the animation then grows
 * inside a box that does not, and paints squashed until the transition ends.
 * app.css reads this property as the snapshot's aspect ratio.
 *
 * Written only while a transition runs, because a custom property on the root
 * can restyle the whole document.
 */
export function useLiveSnapshotRatio(ref: RefObject<HTMLElement | null>) {
  useEffect(() => {
    const element = ref.current;
    // Every browser with activeViewTransition also has the observer API used here.
    if (!element || !("activeViewTransition" in document)) return;

    const rootStyle = document.documentElement.style;
    let tracked: ViewTransition | null = null;

    const observer = new ResizeObserver(([entry]) => {
      const transition = (document as TransitionDocument).activeViewTransition;
      const box = entry?.borderBoxSize[0];
      if (!transition || !box) return;

      rootStyle.setProperty(RATIO_PROPERTY, `${box.inlineSize} / ${box.blockSize}`);
      if (tracked === transition) return;
      tracked = transition;
      const clear = () => {
        // A newer transition may have taken over the property.
        if (tracked !== transition) return;
        tracked = null;
        rootStyle.removeProperty(RATIO_PROPERTY);
      };
      transition.finished.then(clear, clear);
    });
    observer.observe(element, { box: "border-box" });
    return () => observer.disconnect();
  }, [ref]);
}
