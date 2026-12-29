import { useCallback, useLayoutEffect, useRef, useState, type ReactNode } from "react";

import { cn } from "@/lib/utils";

/**
 * A scroll area whose top and bottom edges fade while more content lies past
 * them, so a list cut off by a header, a footer or a tab bar reads as one that
 * goes on. `className` places and sizes the area.
 */
export function ScrollFade({ className, children }: { className?: string; children: ReactNode }) {
  const areaRef = useRef<HTMLDivElement>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const [above, setAbove] = useState(false);
  const [below, setBelow] = useState(false);
  const measure = useCallback(() => {
    const area = areaRef.current;
    if (!area) return;
    setAbove(area.scrollTop > 1);
    setBelow(area.scrollHeight - area.clientHeight - area.scrollTop > 1);
  }, []);

  // The observer also reports once when it starts: that is the first measure.
  useLayoutEffect(() => {
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(areaRef.current!);
    observer.observe(contentRef.current!);
    return () => observer.disconnect();
  }, [measure]);

  return (
    <div
      ref={areaRef}
      onScroll={measure}
      // The scroll padding keeps a row reached by keyboard clear of both fades.
      className={cn(
        "scroll-py-6 overflow-y-auto",
        (above || below) &&
          "[mask-image:linear-gradient(to_bottom,var(--fade-top),black_1.5rem,black_calc(100%-1.5rem),var(--fade-bottom))]",
        above ? "[--fade-top:transparent]" : "[--fade-top:black]",
        below ? "[--fade-bottom:transparent]" : "[--fade-bottom:black]",
        className,
      )}
    >
      <div ref={contentRef}>{children}</div>
    </div>
  );
}
