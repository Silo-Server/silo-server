import type { ExecutionResult, TaskCategory } from "@/api/types";
import type { MessageKey, Translate, useServerText } from "@/i18n";

type ServerText = ReturnType<typeof useServerText>;

/** The label of each scheduled-task category, on the task list and a task's page. */
export const TASK_CATEGORY_LABELS: Record<TaskCategory, MessageKey> = {
  library: "web.admin.tasks.category.library",
  metadata: "web.admin.tasks.category.metadata",
  system: "web.admin.tasks.category.system",
};

const SKIP_REASONS: Record<NonNullable<ExecutionResult["skip_reason"]>, MessageKey> = {
  setup_incomplete: "web.admin.common.taskStatus.skipReason.setup_incomplete",
  disabled: "web.admin.common.taskStatus.skipReason.disabled",
  not_stored: "web.admin.common.taskStatus.skipReason.not_stored",
  no_providers: "web.admin.common.taskStatus.skipReason.no_providers",
};

/** Why a run did nothing, or undefined when it ran or this build doesn't know the reason. */
export function taskSkipText(t: Translate, result: Pick<ExecutionResult, "skip_reason">) {
  const key = result.skip_reason && (SKIP_REASONS[result.skip_reason] as MessageKey | undefined);
  return key && t(key);
}

/**
 * A scheduled task's name or description in the interface language. Silo's own
 * tasks have a catalog entry keyed by the task's stable id
 * (`web.admin.tasks.task.<id>.name`, `-` written as `_`); a task without one,
 * such as a plugin's, shows the server's English as sent.
 */
export function taskText(
  serverText: ServerText,
  task: { key: string; name: string; description?: string },
  field: "name" | "description",
): string {
  const english = field === "name" ? task.name : (task.description ?? "");
  if (!/^[a-z0-9_-]+$/.test(task.key)) {
    return english;
  }
  return serverText(
    `web.admin.tasks.task.${task.key.replaceAll("-", "_")}.${field}`,
    undefined,
    english,
  );
}
