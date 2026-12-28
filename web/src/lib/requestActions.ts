import {
  performRequestAction,
  type RequestSystemAction,
  type RequestSystemActionBody,
  type RequestSystemActionResult,
  type RequestSystemForm,
  type RequestSystemRecord,
} from "@/api/requestSystem";
import type { RequestMediaType } from "@/api/types";
import {
  isTransientV2Error,
  problemFieldDetail,
  V2ProblemError,
  v2ErrorText,
} from "@/api/v2/request";
import { t } from "@/i18n";
import type { RequestFormValues } from "@/lib/requestForm";
import { randomUUID } from "@/lib/uuid";

/** What a person wants done: ask for a title, or act on a request. */
export type RequestActionTarget =
  | {
      type: "create";
      mediaType: RequestMediaType;
      tmdbID: number;
      /** Names the title in the dialog. */
      title: string;
      seasons?: number[];
      catalogSeasonID?: string;
    }
  | { type: "record"; record: RequestSystemRecord; action: RequestSystemAction };

export type RequestActionOutcome =
  | { type: "form"; form: RequestSystemForm }
  | { type: "done"; message?: string }
  | { type: "invalid"; errors: Record<string, string> }
  /** The request system said no, in its own words. */
  | { type: "refused"; message: string }
  /** The request changed since it was read. */
  | { type: "stale" }
  /** No answer from the request system, or an error on the way. */
  | { type: "failed"; message: string };

const ACTION_KINDS = ["create", "approve", "decline", "cancel", "retry", "other"] as const;
type ActionKind = (typeof ACTION_KINDS)[number];

function actionKind(kind: string): ActionKind {
  return ACTION_KINDS.find((known) => known === kind) ?? "other";
}

/** Tells targets apart, to show which button is busy. */
export function requestTargetKey(target: RequestActionTarget): string {
  return target.type === "create"
    ? `${target.mediaType}-${target.tmdbID}-${target.seasons?.join(",") ?? ""}`
    : `${target.record.id}-${target.action.id}`;
}

function actionBody(
  target: RequestActionTarget,
  values: RequestFormValues,
): RequestSystemActionBody {
  const given = Object.keys(values).length > 0 ? { values } : {};
  if (target.type === "create") {
    return {
      action_id: "create",
      kind: "create",
      media_type: target.mediaType,
      tmdb_id: target.tmdbID,
      ...(target.catalogSeasonID ? { catalog_season_id: target.catalogSeasonID } : {}),
      ...(target.seasons?.length ? { seasons: target.seasons } : {}),
      ...given,
    };
  }
  return {
    action_id: target.action.id,
    kind: actionKind(target.action.kind),
    record_id: target.record.id,
    record_revision: target.record.revision,
    ...given,
  };
}

function outcomeOf(result: RequestSystemActionResult): RequestActionOutcome {
  switch (result.result) {
    case "done":
      return { type: "done", message: result.message || undefined };
    case "form":
      if (result.form) return { type: "form", form: result.form };
      break;
    case "invalid":
      return { type: "invalid", errors: result.field_errors ?? {} };
    case "refused":
      return { type: "refused", message: result.message || t("web.requests.system.actionFailed") };
    case "stale":
      return { type: "stale" };
  }
  return { type: "failed", message: t("web.requests.system.actionFailed") };
}

const VALUE_LOCATION = "body.values.";

function outcomeOfError(error: unknown, fallback: string): RequestActionOutcome {
  if (error instanceof V2ProblemError) {
    // Silo itself refuses a value the person was not offered, before the plugin sees it.
    const errors = (error.problem.errors ?? []).filter((one) =>
      one.location?.startsWith(VALUE_LOCATION),
    );
    if (errors.length > 0) {
      return {
        type: "invalid",
        errors: Object.fromEntries(
          errors.map((one) => [
            one.location!.slice(VALUE_LOCATION.length),
            problemFieldDetail(one),
          ]),
        ),
      };
    }
  }
  return { type: "failed", message: v2ErrorText(error, fallback) };
}

/** The attempt may have gone through, or is still running: only its own id can tell. */
function isUnsettled(error: unknown): boolean {
  return (
    isTransientV2Error(error) ||
    (error instanceof V2ProblemError && error.status === 409 && error.retryAfterSeconds !== null)
  );
}

/**
 * Sends actions and keeps their submission ids. The server answers a repeated
 * id with the first result, so an attempt whose answer got lost is repeated
 * with the id it had, and anything else gets a new one: other values, another
 * revision, or the same thing again after an answer.
 */
export class RequestActionSender {
  private unsettled = new Map<string, string>();

  /** Asks what the action needs. Changes nothing. */
  async preview(
    target: RequestActionTarget,
    values: RequestFormValues = {},
    signal?: AbortSignal,
  ): Promise<RequestActionOutcome> {
    try {
      const body = { ...actionBody(target, values), preview: true };
      return outcomeOf(await performRequestAction(body, signal));
    } catch (error) {
      return outcomeOfError(error, t("web.requests.system.actionFailed"));
    }
  }

  async submit(
    target: RequestActionTarget,
    values: RequestFormValues = {},
  ): Promise<RequestActionOutcome> {
    const body = actionBody(target, values);
    const attempt = JSON.stringify(body);
    const submissionID = this.unsettled.get(attempt) ?? randomUUID();
    this.unsettled.set(attempt, submissionID);
    try {
      const result = await performRequestAction({ ...body, submission_id: submissionID });
      this.unsettled.delete(attempt);
      return outcomeOf(result);
    } catch (error) {
      if (!isUnsettled(error)) this.unsettled.delete(attempt);
      return outcomeOfError(error, t("web.requests.system.unconfirmed"));
    }
  }
}
