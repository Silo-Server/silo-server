/**
 * Step 2 of the introduction, Bring your watch history. The sheet shows it
 * only when the compact flow offers the `watch_history` action, and renders
 * the sheet's own Not now and Start watching under it.
 */
export interface WatchHistoryStepProps {
  /** The web route the `watch_history` action names, if any. */
  route?: string;
  /** A write is under way; controls should be disabled. */
  busy: boolean;
  /**
   * The person brought their history in (or started to). Records the
   * `watch_history` task as answered. With `leave`, the introduction then
   * ends (progress completed) and the app goes to that route; without it,
   * the next step shows, or the introduction ends when this was the last.
   */
  onAnswered: (options?: { leave?: string }) => void;
  /** The same as the sheet's Not now on this step. */
  onNotNow: () => void;
  /** The same as the sheet's Start watching on this step. */
  onStartWatching: () => void;
}

/** History import doesn't offer this step yet, so it renders nothing. */
export function WatchHistoryStep(_props: WatchHistoryStepProps) {
  return null;
}
