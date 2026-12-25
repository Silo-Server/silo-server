// @vitest-environment jsdom

import { afterEach, expect, it, vi } from "vitest";
import "foliate-js/view.js";

afterEach(() => vi.unstubAllGlobals());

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
  const view = document.createElement("foliate-view") as HTMLElement & {
    open: (book: unknown) => Promise<void>;
    renderer: HTMLElement;
  };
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
