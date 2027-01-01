// @vitest-environment jsdom

import { afterEach, expect, it, vi } from "vitest";
import "foliate-js/view.js";

type TestView = HTMLElement & {
  open: (book: unknown) => Promise<void>;
  renderer: HTMLElement & { goTo: (target: { index: number }) => Promise<void> };
};

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("tells the reader why the renderer reported a location", async () => {
  // The reader keeps the saved place when the reason says only the layout changed.
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const view = document.createElement("foliate-view") as TestView;
  await view.open({
    rendition: { layout: "pre-paginated" },
    sections: [{ id: "a", size: 100 }],
  });

  const reasons: unknown[] = [];
  view.addEventListener("relocate", (event) => {
    reasons.push((event as CustomEvent<{ reason?: string }>).detail.reason);
  });
  view.renderer.dispatchEvent(
    new CustomEvent("relocate", { detail: { reason: "anchor", range: null, index: 0 } }),
  );
  expect(reasons).toEqual(["anchor"]);
});

it("tells a scrolled page's layout change from the reader scrolling", async () => {
  let resized = () => {};
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(callback: () => void) {
        resized = callback;
      }
      observe() {}
      unobserve() {}
    },
  );
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      observe() {}
      disconnect() {}
    },
  );
  const view = document.createElement("foliate-view") as TestView;
  await view.open({
    rendition: { layout: "pre-paginated", viewport: { width: 100, height: 100 } },
    sections: Array.from({ length: 10 }, (_, id) => ({ id, size: 100 })),
  });
  const { renderer } = view;

  // jsdom has no layout: square pages, one below the other, in a window 300px high.
  let width = 100;
  const define = (element: Element, layout: Record<string, () => number>) => {
    for (const [name, get] of Object.entries(layout))
      Object.defineProperty(element, name, { configurable: true, get });
  };
  renderer.getBoundingClientRect = () => new DOMRect(0, 0, width, 300);
  define(renderer, { scrollHeight: () => width * 10, clientHeight: () => 300 });
  vi.spyOn(renderer.shadowRoot!, "append").mockImplementation((container) => {
    (container as Element).append = (page) => {
      const element = page as HTMLElement;
      const height = () => parseFloat(element.style.height) || 0;
      const top = () => Number(element.dataset.index) * height();
      define(element, { offsetTop: top, offsetHeight: height });
      element.scrollIntoView = () => (renderer.scrollTop = top());
      element.getBoundingClientRect = () =>
        new DOMRect(0, top() - renderer.scrollTop, height(), height());
    };
  });
  renderer.setAttribute("flow", "scrolled");

  const reasons: unknown[] = [];
  view.addEventListener("relocate", (event) => {
    reasons.push((event as CustomEvent<{ reason?: string }>).detail.reason);
  });
  vi.useFakeTimers();
  const settle = () => {
    renderer.dispatchEvent(new Event("scroll"));
    vi.advanceTimersByTime(150);
  };

  renderer.scrollTop = 400;
  settle();
  // Wider pages are taller, so keeping the same page on top scrolls the window.
  width = 150;
  resized();
  expect(renderer.scrollTop).toBe(600);
  settle();
  renderer.scrollTop = 700;
  settle();
  // A page can load between a contents jump and its scroll event.
  await renderer.goTo({ index: 6 });
  width = 160;
  resized();
  settle();
  expect(reasons).toEqual(["scroll", "anchor", "scroll", "scroll"]);
});
