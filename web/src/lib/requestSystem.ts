import type { RequestSystemRecord, RequestSystemTitle } from "@/api/requestSystem";
import type { RequestState } from "@/api/types";

/** The phases with a look of their own; any other one is drawn neutrally. */
export const REQUEST_PHASES = [
  "waiting",
  "working",
  "done",
  "attention",
  "ended",
  "removed",
] as const;
export type RequestPhase = (typeof REQUEST_PHASES)[number];

export function knownPhase(phase: string): RequestPhase | undefined {
  return REQUEST_PHASES.find((known) => known === phase);
}

const CLOSED_PHASES: readonly string[] = ["done", "ended", "removed"];

/** Still under way. A phase this build does not know counts as open. */
export function isOpenRecord(record: Pick<RequestSystemRecord, "phase">): boolean {
  return !CLOSED_PHASES.includes(record.phase);
}

/** Whether a record is for a season. One without seasons is for the whole series. */
export function coversSeason(
  record: Pick<RequestSystemRecord, "seasons">,
  season: number,
): boolean {
  return !record.seasons?.length || record.seasons.includes(season);
}

/** What requests mean for one title while a plugin runs them. */
export interface PluginTitleState {
  /** The request to show on a card: the viewer's own open one first. */
  record: RequestSystemRecord | undefined;
  /** Every request of the title, open ones first. */
  records: readonly RequestSystemRecord[];
  /** The built-in system still has an open request for the title. */
  builtInOpen: boolean;
  requestable: boolean;
}

/**
 * Reads a title's state. `builtIn` is the state the /requests operations gave
 * for it: when they report a request and the plugin has none open, it is one
 * the built-in system is still finishing, and the title can't be requested
 * until it is.
 */
export function pluginTitleState(
  title: Pick<RequestSystemTitle, "records" | "requestable">,
  builtIn: Pick<RequestState, "status"> | undefined,
  inLibrary: boolean,
): PluginTitleState {
  const open = title.records.filter(isOpenRecord);
  const record =
    open.find((one) => one.mine) ??
    open[0] ??
    // In the library, only a delivered request still says something.
    title.records.find((one) => (inLibrary ? one.phase === "done" : true));
  const builtInOpen = Boolean(builtIn?.status) && open.length === 0;
  return {
    record,
    records: title.records,
    builtInOpen,
    requestable: title.requestable && !builtInOpen,
  };
}

/** A part's progress as a percentage, or undefined when its size is unknown. */
export function partPercent(part: { done?: number; total?: number }): number | undefined {
  if (!part.total || part.total <= 0) return undefined;
  return Math.min(100, Math.max(0, Math.round(((part.done ?? 0) / part.total) * 100)));
}
