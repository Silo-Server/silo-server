import {
  createElement,
  lazy,
  use,
  useEffect,
  useLayoutEffect,
  type ComponentProps,
  type ReactNode,
} from "react";

import { requestExtraMessages } from "./catalog";
import { ensureExtraMessages, extraMessagesReady } from "./format";

/** The component types `React.lazy` accepts. */
type LazyComponent = Awaited<ReturnType<Parameters<typeof lazy>[0]>>["default"];

/**
 * How long a failure stands when no route or dialog delivered it, because
 * every one waiting on it closed first. The next one to open loads again.
 */
const UNDELIVERED_FAILURE_MS = 1_000;

interface ExtraMessagesWait {
  promise: Promise<void>;
  failure?: { error: unknown; at: number };
}

let wait: ExtraMessagesWait | undefined;

/**
 * The wait for lazy-route extra text, shared by every lazy route and dialog;
 * undefined once the text is ready. A failed wait stands until a mount
 * delivers it to an error boundary (`ExtraMessagesFailed`), then the next
 * caller starts a new load.
 */
function extraMessagesWait(): ExtraMessagesWait | undefined {
  if (extraMessagesReady()) {
    wait = undefined;
    return undefined;
  }
  if (wait?.failure && Date.now() - wait.failure.at >= UNDELIVERED_FAILURE_MS) {
    wait = undefined;
  }
  if (!wait) {
    const entry: ExtraMessagesWait = { promise: ensureExtraMessages() };
    entry.promise.catch((error: unknown) => {
      entry.failure = { error, at: Date.now() };
    });
    wait = entry;
  }
  return wait;
}

/**
 * Throws a failed wait's error to the error boundary from a layout effect,
 * not during render. React renders a mount more than once before it commits
 * (StrictMode, retries), and each of those renders must see the same failure;
 * the commit happens once, so the wait is cleared there and the next mount
 * (reopening, or the boundary's retry) loads again.
 */
function ExtraMessagesFailed({ entry, error }: { entry: ExtraMessagesWait; error: unknown }) {
  useLayoutEffect(() => {
    if (wait === entry) wait = undefined;
    throw error;
  }, [entry, error]);
  return null;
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
    const current = extraMessagesWait();
    if (current?.failure) {
      return createElement(ExtraMessagesFailed, { entry: current, error: current.failure.error });
    }
    if (current) {
      void loadCode().catch(() => undefined);
      use(current.promise);
    }
    return createElement(Component, props);
  };
}
