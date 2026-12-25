import { useEffect, type RefObject } from "react";

// Older browsers and TypeScript's older DOM types lack this property.
type TransitionDocument = Document & { readonly activeViewTransition?: ViewTransition | null };

/**
 * Keeps the incoming `main-content` view-transition snapshot at the live
 * page's proportions.
 *
 * Firefox paints that snapshot live but keeps the aspect ratio it had when it
 * was captured. A page whose sections load during the animation then grows
 * inside a box that does not, and paints squashed until the transition ends.
 *
 * The ratio is set with an animation on the snapshot itself. A custom property
 * on the root would reach it too, but every write would restyle the whole page
 * in the middle of the transition.
 */
export function useLiveSnapshotRatio(ref: RefObject<HTMLElement | null>) {
  useEffect(() => {
    const element = ref.current;
    // Every browser with activeViewTransition also has the APIs used here.
    if (!element || !("activeViewTransition" in document)) return;

    const observer = new ResizeObserver(([entry]) => {
      const transition = (document as TransitionDocument).activeViewTransition;
      const box = entry?.borderBoxSize[0];
      if (!transition || !box) return;

      const ratio = `${box.inlineSize} / ${box.blockSize}`;
      const hold = document.documentElement.animate(
        { aspectRatio: [ratio, ratio] },
        { pseudoElement: "::view-transition-new(main-content)", fill: "forwards" },
      );
      // A finished animation keeps its value without prolonging the transition.
      hold.finish();
      const release = () => hold.cancel();
      transition.finished.then(release, release);
    });
    observer.observe(element, { box: "border-box" });
    return () => observer.disconnect();
  }, [ref]);
}
