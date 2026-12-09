import { lazy, type LazyExoticComponent } from "react";

import { ensureExtraMessages } from "./format";

/** The component types `React.lazy` accepts. */
type LazyComponent = Awaited<ReturnType<Parameters<typeof lazy>[0]>>["default"];

/**
 * `React.lazy` for a route or dialog that shows lazy-route extra text: its
 * chunk and the `?part=extra` catalog part load together, so it never renders
 * that text empty.
 */
export function lazyWithExtraMessages<T extends LazyComponent>(
  load: () => Promise<{ default: T }>,
): LazyExoticComponent<T> {
  return lazy(() => Promise.all([load(), ensureExtraMessages()]).then(([module]) => module));
}
