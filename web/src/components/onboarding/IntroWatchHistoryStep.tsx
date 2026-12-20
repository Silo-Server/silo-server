import type { Ref } from "react";
import type { MessageKey } from "@/i18n";

/**
 * Step 2 of the introduction, Bring your watch history. The sheet shows it
 * only when the compact flow offers the `watch_history` action. The sheet
 * renders the step's heading (WATCH_HISTORY_STEP_TITLE), its Not now and its
 * Start watching; the step renders its body and its own main action.
 */
export interface WatchHistoryStepProps {
  /** The web route the `watch_history` action names, if any. */
  route?: string;
  /** A write is under way, or the step just appeared: keep controls disabled. */
  busy: boolean;
  /** Put on the step's main action, which takes focus when the step shows. */
  primaryRef: Ref<HTMLButtonElement>;
  /**
   * Leave the introduction for the import: it ends (progress completed) and
   * the app goes to `route`. It records no task; history import records
   * `watch_history` answered when an import actually starts.
   */
  onLeaveForImport: (route: string) => void;
}

/**
 * The step's heading. History import doesn't offer the step yet, so there is
 * none, and the sheet keeps its welcome heading.
 */
export const WATCH_HISTORY_STEP_TITLE: MessageKey | null = null;

/** History import doesn't offer this step yet, so it renders nothing. */
export function WatchHistoryStep(_props: WatchHistoryStepProps) {
  return null;
}
