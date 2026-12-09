/**
 * Loads the ItemDetail route chunk. App.tsx lazy-loads the route through this
 * factory, and ViewTransitionLink calls prefetchItemDetail when the user shows
 * intent on an item card or link, so cold Home avoids downloading the chunk
 * unconditionally while navigation still lands with it warmed.
 */
export function importItemDetail() {
  return import("@/pages/ItemDetail/index");
}

/** Starts the ItemDetail chunk download ahead of navigation. */
export function prefetchItemDetail() {
  // Nothing to report here: the route imports the chunk again when it renders
  // and reports a failure through the route's error handling.
  importItemDetail().catch(() => undefined);
}
