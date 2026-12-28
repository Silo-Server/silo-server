import type { ExecutionResult } from "@/api/types";
import { messageNumberingSystem, type Translate } from "@/i18n";
import { appLanguage, joinList } from "@/lib/appLocale";

const LIMIT_UNITS = [
  { unit: "hour", size: 3_600_000 },
  { unit: "minute", size: 60_000 },
  { unit: "second", size: 1000 },
  { unit: "millisecond", size: 1 },
] as const;

/** A max runtime in short units, leaving out the zero ones: "2 hr", "1 min, 30 sec". */
function formatLimit(ms: number): string {
  const numberingSystem = messageNumberingSystem();
  const parts: string[] = [];
  let rest = ms;
  for (const { unit, size } of LIMIT_UNITS) {
    const count = Math.floor(rest / size);
    rest %= size;
    if (count === 0) continue;
    parts.push(
      new Intl.NumberFormat(appLanguage(), {
        style: "unit",
        unit,
        unitDisplay: "short",
        numberingSystem,
      }).format(count),
    );
  }
  return joinList(parts);
}

/**
 * Why a task run failed or stopped, in the interface language, or undefined
 * when there is nothing to say.
 */
export function taskErrorText(
  t: Translate,
  result: Pick<ExecutionResult, "status" | "error_message" | "stop_reason" | "max_runtime_ms">,
): string | undefined {
  // The server sends a fixed English sentence for every failed run and keeps
  // the cause in its diagnostics, so the status says it here.
  if (result.status === "failed") return t("web.admin.common.taskStatus.failedDetails");
  if (result.stop_reason === "max_runtime" && result.max_runtime_ms) {
    return t("web.admin.common.taskStatus.maxRuntimeReached", {
      limit: formatLimit(result.max_runtime_ms),
    });
  }
  return result.error_message?.trim() || undefined;
}
