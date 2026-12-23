import type {
  RequestSystemAction,
  RequestSystemRecord,
  RequestSystemTitle,
} from "@/api/requestSystem";
import type { MessageKey } from "@/i18n";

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

const PHASE_TEXT: Record<RequestPhase, MessageKey> = {
  waiting: "web.requests.system.phase.waiting",
  working: "web.requests.system.phase.working",
  done: "web.requests.system.phase.done",
  attention: "web.requests.system.phase.attention",
  ended: "web.requests.system.phase.ended",
  removed: "web.requests.system.phase.removed",
};

/** The word for a phase when the plugin has none of its own. */
export function phaseText(
  t: (key: MessageKey) => string,
  { phase, approval }: Pick<RequestSystemRecord, "phase" | "approval">,
): string {
  if (phase === "waiting" && approval === "pending") return t("web.requests.system.phase.approval");
  if (phase === "ended" && approval === "declined") return t("web.requests.status.declined");
  const known = knownPhase(phase);
  return known ? t(PHASE_TEXT[known]) : "";
}

/** Where a request stands: the plugin's words, or the usual ones for its phase. */
export function recordText(
  t: (key: MessageKey) => string,
  record: Pick<RequestSystemRecord, "label" | "phase" | "approval">,
): string {
  return record.label || phaseText(t, record);
}

const ACTION_TEXT: Partial<Record<string, MessageKey>> = {
  approve: "web.requests.system.action.approve",
  decline: "web.requests.system.action.decline",
  cancel: "web.requests.cancel.action",
  retry: "common.tryAgain",
};

/** What an action's button says: the plugin's words, or the usual ones for its kind. */
export function actionText(
  t: (key: MessageKey) => string,
  { label, kind }: Pick<RequestSystemAction, "label" | "kind">,
): string {
  const usual = ACTION_TEXT[kind];
  return label || (usual ? t(usual) : "");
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
  /** The built-in system still has an open request for the title, which `records` leaves out. */
  builtInOpen: boolean;
  requestable: boolean;
}

export function pluginTitleState(
  title: Pick<RequestSystemTitle, "records" | "requestable" | "built_in_open">,
  inLibrary: boolean,
): PluginTitleState {
  const open = title.records.filter(isOpenRecord);
  const record =
    open.find((one) => one.mine) ??
    open[0] ??
    // In the library, only a delivered request still says something.
    title.records.find((one) => (inLibrary ? one.phase === "done" : true));
  return {
    record,
    records: title.records,
    builtInOpen: title.built_in_open,
    requestable: title.requestable,
  };
}

/** A part's progress as a percentage, or undefined when its size is unknown. */
export function partPercent(part: { done?: number; total?: number }): number | undefined {
  if (!part.total || part.total <= 0) return undefined;
  return Math.min(100, Math.max(0, Math.round(((part.done ?? 0) / part.total) * 100)));
}
