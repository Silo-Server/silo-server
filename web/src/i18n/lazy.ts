import { createElement, lazy, use, useEffect, type ComponentProps, type ReactNode } from "react";

import { requestExtraMessages } from "./catalog";
import { ensureExtraMessages, extraMessagesReady } from "./format";

/** The component types `React.lazy` accepts. */
type LazyComponent = Awaited<ReturnType<Parameters<typeof lazy>[0]>>["default"];

/**
 * A failed wait keeps failing this long, so React's immediate re-render after
 * the error reaches the error boundary instead of starting another load.
 */
const FAILED_WAIT_MS = 1_000;

interface ExtraMessagesWait {
  promise: Promise<void>;
  failedAt?: number;
}

let wait: ExtraMessagesWait | undefined;

/**
 * The wait for lazy-route extra text, shared by every lazy route and dialog;
 * undefined once the text is ready. A failed wait stands for `FAILED_WAIT_MS`,
 * then the next caller starts a new load.
 */
function extraMessagesWait(): Promise<void> | undefined {
  if (extraMessagesReady()) {
    wait = undefined;
    return undefined;
  }
  if (wait?.failedAt !== undefined && Date.now() - wait.failedAt >= FAILED_WAIT_MS) {
    wait = undefined;
  }
  if (!wait) {
    const entry: ExtraMessagesWait = { promise: ensureExtraMessages() };
    entry.promise.catch(() => {
      entry.failedAt = Date.now();
    });
    wait = entry;
  }
  return wait.promise;
}

/**
 * `React.lazy` for a route or dialog that shows lazy-route extra text. Its
 * chunk and the `?part=extra` catalog part download together, and it renders
 * only once both have loaded, so that text never renders empty.
 *
 * `React.lazy` caches only the code import. The text is awaited outside it,
 * so a failed text load reaches the error boundary once, and the next render
 * (reopening the route, or a successful prefetch in between) loads it again.
 */
export function lazyWithExtraMessages<T extends LazyComponent>(
  load: () => Promise<{ default: T }>,
): (props: ComponentProps<T>) => ReactNode {
  let code: Promise<{ default: T }> | undefined;
  const loadCode = () => (code ??= load());
  const Component = lazy(loadCode);

  return function WithExtraMessages(props) {
    // Opening one also retries a language's own part that failed to load.
    useEffect(() => requestExtraMessages({ retryNow: true }), []);
    const pending = extraMessagesWait();
    if (pending) {
      void loadCode().catch(() => undefined);
      use(pending);
    }
    return createElement(Component, props);
  };
}
